package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---------------------------------------------------------------------------
// App / Tenant
// ---------------------------------------------------------------------------

type App struct {
	db *pgxpool.Pool
}

type Tenant struct {
	ID   int64
	Name string
	Slug string
}

// tenantFrom หาว่า request นี้เป็นของ tenant ไหน
//  1. จาก Host header (เช่น brand-a.localhost)  <- วิธีหลัก เหมือนของจริงที่ใช้ custom domain
//  2. fallback: ?tenant=slug หรือ cookie "tenant" (สะดวกตอนเปิดผ่าน localhost ตรงๆ)
func (a *App) tenantFrom(r *http.Request) (*Tenant, error) {
	host := strings.ToLower(r.Host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}

	t := &Tenant{}
	err := a.db.QueryRow(r.Context(),
		`SELECT t.id, t.name, t.slug
		   FROM tenant_domains d JOIN tenants t ON t.id = d.tenant_id
		  WHERE d.domain = $1`, host).Scan(&t.ID, &t.Name, &t.Slug)
	if err == nil {
		return t, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	slug := r.URL.Query().Get("tenant")
	if slug == "" {
		if c, e := r.Cookie("tenant"); e == nil {
			slug = c.Value
		}
	}
	if slug == "" {
		return nil, pgx.ErrNoRows
	}
	err = a.db.QueryRow(r.Context(),
		`SELECT id, name, slug FROM tenants WHERE slug = $1`, slug).Scan(&t.ID, &t.Name, &t.Slug)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

const codeAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

func newShortCode() string {
	b := make([]byte, 7)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	out := make([]byte, len(b))
	for i := range b {
		out[i] = codeAlphabet[int(b[i])%len(codeAlphabet)]
	}
	return string(out)
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// buildDest แทนที่ macro {click_id} {sub1..3} ใน URL ปลายทาง
// ถ้า URL ไม่มี {click_id} จะต่อ ?click_id=... ท้าย URL ให้
func buildDest(dest, clickID string, q url.Values) string {
	hasMacro := strings.Contains(dest, "{click_id}")
	rep := strings.NewReplacer(
		"{click_id}", url.QueryEscape(clickID),
		"{sub1}", url.QueryEscape(q.Get("sub1")),
		"{sub2}", url.QueryEscape(q.Get("sub2")),
		"{sub3}", url.QueryEscape(q.Get("sub3")),
	)
	dest = rep.Replace(dest)
	if hasMacro {
		return dest
	}
	u, err := url.Parse(dest)
	if err != nil {
		return dest
	}
	qq := u.Query()
	qq.Set("click_id", clickID)
	u.RawQuery = qq.Encode()
	return u.String()
}

func httpError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// ---------------------------------------------------------------------------
// Tracking: คลิก -> บันทึก -> redirect
// ---------------------------------------------------------------------------

func (a *App) handleClick(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFrom(r)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "unknown tenant (ใช้ brand-a.localhost หรือ brand-b.localhost)", http.StatusNotFound)
			return
		}
		httpError(w, err)
		return
	}

	code := r.PathValue("code")
	var linkID, affID, offerID int64
	var dest string
	err = a.db.QueryRow(r.Context(),
		`SELECT l.id, l.affiliate_id, l.offer_id, o.destination_url
		   FROM tracking_links l
		   JOIN offers o     ON o.id = l.offer_id
		   JOIN affiliates a ON a.id = l.affiliate_id
		  WHERE l.short_code = $1 AND l.tenant_id = $2
		    AND o.status = 'active' AND a.status = 'active'`,
		code, t.ID).Scan(&linkID, &affID, &offerID, &dest)
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		httpError(w, err)
		return
	}

	clickID := randHex(12)
	q := r.URL.Query()
	_, err = a.db.Exec(r.Context(),
		`INSERT INTO clicks (click_id, tenant_id, link_id, affiliate_id, offer_id,
		                     ip, user_agent, referrer, sub1, sub2, sub3)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		clickID, t.ID, linkID, affID, offerID,
		clientIP(r), r.UserAgent(), r.Referer(),
		q.Get("sub1"), q.Get("sub2"), q.Get("sub3"))
	if err != nil {
		httpError(w, err)
		return
	}

	http.Redirect(w, r, buildDest(dest, clickID, q), http.StatusFound)
}

// ---------------------------------------------------------------------------
// Postback: advertiser แจ้งว่ามียอดขาย -> สร้าง conversion + ledger (idempotent)
// ---------------------------------------------------------------------------

type convResult int

const (
	convOK convResult = iota
	convDuplicate
	convInvalid
)

func (a *App) recordConversion(ctx context.Context, tenantID int64, clickID, orderID, status, secret string, payoutOverride *float64) (convResult, int64, error) {
	tx, err := a.db.Begin(ctx)
	if err != nil {
		return convInvalid, 0, err
	}
	defer tx.Rollback(ctx)

	// หา click + ตรวจ secret ของ advertiser เจ้าของ offer นั้น
	var affID, offerID int64
	var defPayout float64
	err = tx.QueryRow(ctx,
		`SELECT c.affiliate_id, c.offer_id, o.payout_amount::float8
		   FROM clicks c
		   JOIN offers o       ON o.id = c.offer_id
		   JOIN products p     ON p.id = o.product_id
		   JOIN advertisers ad ON ad.id = p.advertiser_id
		  WHERE c.click_id = $1 AND c.tenant_id = $2 AND ad.postback_secret = $3`,
		clickID, tenantID, secret).Scan(&affID, &offerID, &defPayout)
	if errors.Is(err, pgx.ErrNoRows) {
		return convInvalid, 0, nil
	}
	if err != nil {
		return convInvalid, 0, err
	}

	payout := defPayout
	if payoutOverride != nil {
		payout = *payoutOverride
	}

	var convID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO conversions (tenant_id, click_id, affiliate_id, offer_id, order_id, status, payout)
		 VALUES ($1,$2,$3,$4,$5,$6,$7::float8)
		 ON CONFLICT (tenant_id, click_id, order_id) DO NOTHING
		 RETURNING id`,
		tenantID, clickID, affID, offerID, orderID, status, payout).Scan(&convID)
	if errors.Is(err, pgx.ErrNoRows) {
		return convDuplicate, 0, nil // postback ซ้ำ
	}
	if err != nil {
		return convInvalid, 0, err
	}

	// เฉพาะที่ approved เท่านั้นถึงจะเข้า ledger เป็นรายได้
	if status == "approved" {
		_, err = tx.Exec(ctx,
			`INSERT INTO ledger_entries (tenant_id, affiliate_id, conversion_id, type, amount)
			 VALUES ($1,$2,$3,'earning',$4::float8)`,
			tenantID, affID, convID, payout)
		if err != nil {
			return convInvalid, 0, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return convInvalid, 0, err
	}
	return convOK, convID, nil
}

func (a *App) handlePostback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	t, err := a.tenantFrom(r)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			http.Error(w, "unknown tenant", http.StatusNotFound)
			return
		}
		httpError(w, err)
		return
	}

	q := r.URL.Query()
	clickID, orderID, secret := q.Get("click_id"), q.Get("order_id"), q.Get("secret")
	status := q.Get("status")
	if status == "" {
		status = "approved"
	}
	if clickID == "" || orderID == "" {
		http.Error(w, "click_id and order_id are required", http.StatusBadRequest)
		return
	}
	if status != "approved" && status != "pending" && status != "rejected" {
		http.Error(w, "status must be approved|pending|rejected", http.StatusBadRequest)
		return
	}
	var override *float64
	if p := q.Get("payout"); p != "" {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || f < 0 {
			http.Error(w, "invalid payout", http.StatusBadRequest)
			return
		}
		override = &f
	}

	res, id, err := a.recordConversion(r.Context(), t.ID, clickID, orderID, status, secret, override)
	if err != nil {
		httpError(w, err)
		return
	}
	switch res {
	case convOK:
		fmt.Fprintf(w, "OK conversion_id=%d status=%s\n", id, status)
	case convDuplicate:
		fmt.Fprintln(w, "DUPLICATE (already recorded, ignored)")
	default:
		http.Error(w, "INVALID click_id or secret", http.StatusForbidden)
	}
}

// ---------------------------------------------------------------------------
// หน้าจำลองของ advertiser (ปลายทางของ redirect) เพื่อให้เห็น flow ครบในเครื่องเดียว
// ---------------------------------------------------------------------------

var landingTpl = template.Must(template.New("landing").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>Demo Advertiser Landing</title></head>
<body style="font-family:sans-serif;margin:20px">
<h2>🛒 หน้าสินค้าของ Advertiser (จำลอง)</h2>
<p>สินค้า: <b>{{.Product}}</b></p>
<p>คุณมาจากลิงก์ affiliate — click_id: <code>{{.ClickID}}</code></p>
<p>ในของจริง เมื่อลูกค้าซื้อสินค้าสำเร็จ ระบบของ advertiser จะยิง postback กลับมา
ที่ระบบเรา ลองกดปุ่มด้านล่างเพื่อจำลองการซื้อ:</p>
<p><a href="{{.PostbackURL}}"><button style="font-size:16px;padding:8px 16px">จำลองการซื้อสินค้า (ยิง postback)</button></a></p>
<p><small>postback URL: <code>{{.PostbackURL}}</code></small></p>
<p><a href="/admin">ไปหน้า Admin เพื่อดูผล</a></p>
</body></html>`))

func (a *App) handleDemoLanding(w http.ResponseWriter, r *http.Request) {
	t, err := a.tenantFrom(r)
	if err != nil {
		http.Error(w, "unknown tenant", http.StatusNotFound)
		return
	}
	clickID := r.URL.Query().Get("click_id")
	var secret string
	err = a.db.QueryRow(r.Context(),
		`SELECT ad.postback_secret
		   FROM clicks c
		   JOIN offers o       ON o.id = c.offer_id
		   JOIN products p     ON p.id = o.product_id
		   JOIN advertisers ad ON ad.id = p.advertiser_id
		  WHERE c.click_id = $1 AND c.tenant_id = $2`, clickID, t.ID).Scan(&secret)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "unknown click_id", http.StatusNotFound)
		return
	}
	if err != nil {
		httpError(w, err)
		return
	}
	pb := "/postback?" + url.Values{
		"click_id": {clickID},
		"order_id": {"ORD-" + randHex(3)},
		"secret":   {secret},
	}.Encode()
	landingTpl.Execute(w, map[string]string{
		"Product":     r.URL.Query().Get("product"),
		"ClickID":     clickID,
		"PostbackURL": pb,
	})
}

// ---------------------------------------------------------------------------
// Admin UI (เรียบง่ายสุดๆ ไม่มี login เพราะเป็นเดโมบน localhost)
// ---------------------------------------------------------------------------

type Page struct {
	Title  string
	Tenant *Tenant
	Host   string
	Flash  string
	Data   any
}

const layout = `<!doctype html>
<html><head><meta charset="utf-8"><title>{{.Title}}</title>
<style>
 body{font-family:sans-serif;margin:20px}
 table{border-collapse:collapse;margin:8px 0 20px}
 td,th{border:1px solid #bbb;padding:4px 10px;text-align:left}
 th{background:#eee}
 nav a{margin-right:14px}
 form{margin:10px 0 20px;padding:10px;border:1px dashed #bbb}
 input,select{margin:0 8px 0 4px}
 code{background:#f3f3f3;padding:1px 4px}
</style></head><body>
<h2>{{.Tenant.Name}} <small style="color:#777">tenant={{.Tenant.Slug}} · host={{.Host}}</small></h2>
<nav>
 <a href="/admin">Dashboard</a><a href="/admin/offers">Offers</a>
 <a href="/admin/affiliates">Affiliates</a><a href="/admin/links">Tracking links</a>
 <a href="/admin/clicks">Clicks</a><a href="/admin/conversions">Conversions</a>
 <a href="/">สลับ tenant</a>
</nav><hr>
{{if .Flash}}<p style="background:#ffd;padding:6px"><b>{{.Flash}}</b></p>{{end}}
{{template "content" .}}
</body></html>`

var pages = map[string]*template.Template{}

func addPage(name, body string) {
	pages[name] = template.Must(template.New(name).Parse(layout + `{{define "content"}}` + body + `{{end}}`))
}

func init() {
	addPage("dashboard", `
<h3>ภาพรวม</h3>
<p>คลิกทั้งหมด: <b>{{.Data.Clicks}}</b> · Conversion (approved): <b>{{.Data.Convs}}</b> · ค่าคอมรวม: <b>{{printf "%.2f" .Data.Payout}}</b></p>
<h3>แยกตาม Offer</h3>
<table><tr><th>Offer</th><th>Status</th><th>Clicks</th><th>Conv</th><th>CR %</th><th>Payout</th></tr>
{{range .Data.Offers}}<tr><td>{{.Name}}</td><td>{{.Status}}</td><td>{{.Clicks}}</td><td>{{.Convs}}</td><td>{{.CR}}</td><td>{{printf "%.2f" .Payout}}</td></tr>{{else}}<tr><td colspan=6>ยังไม่มีข้อมูล</td></tr>{{end}}
</table>
<h3>แยกตาม Affiliate</h3>
<table><tr><th>Affiliate</th><th>Clicks</th><th>Conv</th><th>ยอดคงเหลือ (ledger)</th></tr>
{{range .Data.Affs}}<tr><td>{{.Name}}</td><td>{{.Clicks}}</td><td>{{.Convs}}</td><td>{{printf "%.2f" .Balance}}</td></tr>{{else}}<tr><td colspan=4>ยังไม่มีข้อมูล</td></tr>{{end}}
</table>`)

	addPage("offers", `
<h3>Offers</h3>
<table><tr><th>ID</th><th>Offer</th><th>Product / Advertiser</th><th>Destination URL</th><th>Payout</th><th>Status</th></tr>
{{range .Data.Offers}}<tr><td>{{.ID}}</td><td>{{.Name}}</td><td>{{.Product}} / {{.Advertiser}}</td><td><code>{{.Dest}}</code></td><td>{{printf "%.2f" .Payout}}</td><td>{{.Status}}</td></tr>{{end}}
</table>
<form method="post" action="/admin/offers">
 <b>เพิ่ม Offer:</b>
 Product <select name="product_id">{{range .Data.Products}}<option value="{{.ID}}">{{.Name}}</option>{{end}}</select>
 ชื่อ <input name="name" required>
 URL ปลายทาง <input name="dest" size="40" value="/demo/landing?product=x&click_id={click_id}" required>
 Payout <input name="payout" size="6" value="100" required>
 <button>เพิ่ม</button>
</form>`)

	addPage("affiliates", `
<h3>Affiliates</h3>
<table><tr><th>ID</th><th>ชื่อ</th><th>Email</th><th>Status</th><th>ยอดคงเหลือ</th></tr>
{{range .Data.Affs}}<tr><td>{{.ID}}</td><td>{{.Name}}</td><td>{{.Email}}</td><td>{{.Status}}</td><td>{{printf "%.2f" .Balance}}</td></tr>{{end}}
</table>
<form method="post" action="/admin/affiliates">
 <b>เพิ่ม Affiliate:</b> ชื่อ <input name="name" required> Email <input name="email" type="email" required> <button>เพิ่ม</button>
</form>`)

	addPage("links", `
<h3>Tracking links</h3>
<p>กดลิงก์เพื่อทดสอบ: ระบบจะบันทึกคลิกแล้ว redirect ไปหน้า advertiser จำลอง</p>
<table><tr><th>Affiliate</th><th>Offer</th><th>Tracking URL</th></tr>
{{range .Data.Links}}<tr><td>{{.Affiliate}}</td><td>{{.Offer}}</td><td><a href="{{.URL}}" target="_blank">{{.URL}}</a></td></tr>{{end}}
</table>
<form method="post" action="/admin/links">
 <b>สร้างลิงก์ใหม่:</b>
 Affiliate <select name="affiliate_id">{{range .Data.Affs}}<option value="{{.ID}}">{{.Name}}</option>{{end}}</select>
 Offer <select name="offer_id">{{range .Data.OfferOpts}}<option value="{{.ID}}">{{.Name}}</option>{{end}}</select>
 <button>สร้าง</button>
</form>`)

	addPage("clicks", `
<h3>คลิกล่าสุด 50 รายการ</h3>
<table><tr><th>เวลา (UTC)</th><th>click_id</th><th>Affiliate</th><th>Offer</th><th>IP</th><th>Conversion</th><th>ทดสอบ</th></tr>
{{range .Data.Clicks}}<tr><td>{{.TS}}</td><td><code>{{.ClickID}}</code></td><td>{{.Affiliate}}</td><td>{{.Offer}}</td><td>{{.IP}}</td><td>{{.ConvStatus}}</td><td><a href="{{.PostbackURL}}" target="_blank">ยิง postback</a></td></tr>{{else}}<tr><td colspan=7>ยังไม่มีคลิก — ไปที่หน้า Tracking links แล้วกดลิงก์</td></tr>{{end}}
</table>`)

	addPage("conversions", `
<h3>Conversions ล่าสุด 50 รายการ</h3>
<table><tr><th>เวลา (UTC)</th><th>order_id</th><th>click_id</th><th>Affiliate</th><th>Offer</th><th>Status</th><th>Payout</th></tr>
{{range .Data.Convs}}<tr><td>{{.TS}}</td><td>{{.OrderID}}</td><td><code>{{.ClickID}}</code></td><td>{{.Affiliate}}</td><td>{{.Offer}}</td><td>{{.Status}}</td><td>{{printf "%.2f" .Payout}}</td></tr>{{else}}<tr><td colspan=7>ยังไม่มี conversion</td></tr>{{end}}
</table>`)
}

func (a *App) render(w http.ResponseWriter, r *http.Request, t *Tenant, name, title string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	err := pages[name].Execute(w, Page{
		Title: title, Tenant: t, Host: r.Host,
		Flash: r.URL.Query().Get("msg"), Data: data,
	})
	if err != nil {
		log.Printf("render %s: %v", name, err)
	}
}

// admin ห่อ handler: หา tenant ให้ และจำ tenant ไว้ใน cookie ถ้าเปิดด้วย ?tenant=
func (a *App) admin(h func(http.ResponseWriter, *http.Request, *Tenant)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t, err := a.tenantFrom(r)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				http.Redirect(w, r, "/", http.StatusFound)
				return
			}
			httpError(w, err)
			return
		}
		if r.URL.Query().Get("tenant") != "" {
			http.SetCookie(w, &http.Cookie{Name: "tenant", Value: t.Slug, Path: "/"})
		}
		h(w, r, t)
	}
}

func redirectMsg(w http.ResponseWriter, r *http.Request, path, msg string) {
	http.Redirect(w, r, path+"?msg="+url.QueryEscape(msg), http.StatusSeeOther)
}

// ----- หน้าเลือก tenant -----

var homeTpl = template.Must(template.New("home").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>White-label Affiliate Demo</title></head>
<body style="font-family:sans-serif;margin:20px">
<h2>White-label Affiliate Platform (เดโม)</h2>
<p>เลือก tenant เพื่อเข้า Admin — แต่ละ tenant เห็นข้อมูลของตัวเองเท่านั้น</p>
<ul>
{{range .Rows}}<li><b>{{.Name}}</b> —
 <a href="http://{{.Domain}}:{{$.Port}}/admin">http://{{.Domain}}:{{$.Port}}/admin</a>
 &nbsp;(หรือ <a href="/admin?tenant={{.Slug}}">/admin?tenant={{.Slug}}</a>)</li>{{end}}
</ul>
</body></html>`))

func (a *App) handleHome(port string) http.HandlerFunc {
	type row struct{ Name, Slug, Domain string }
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.db.Query(r.Context(),
			`SELECT t.name, t.slug, COALESCE(min(d.domain), '')
			   FROM tenants t LEFT JOIN tenant_domains d ON d.tenant_id = t.id
			  GROUP BY t.id ORDER BY t.id`)
		if err != nil {
			httpError(w, err)
			return
		}
		defer rows.Close()
		var list []row
		for rows.Next() {
			var x row
			if err := rows.Scan(&x.Name, &x.Slug, &x.Domain); err != nil {
				httpError(w, err)
				return
			}
			list = append(list, x)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		homeTpl.Execute(w, struct {
			Port string
			Rows []row
		}{port, list})
	}
}

// ----- Dashboard -----

type offerStat struct {
	Name, Status  string
	Clicks, Convs int64
	Payout        float64
}

func (o offerStat) CR() string {
	if o.Clicks == 0 {
		return "0.00"
	}
	return fmt.Sprintf("%.2f", float64(o.Convs)*100/float64(o.Clicks))
}

type affStat struct {
	ID            int64
	Name, Email   string
	Status        string
	Clicks, Convs int64
	Balance       float64
}

func (a *App) handleDashboard(w http.ResponseWriter, r *http.Request, t *Tenant) {
	ctx := r.Context()
	var d struct {
		Clicks, Convs int64
		Payout        float64
		Offers        []offerStat
		Affs          []affStat
	}
	err := a.db.QueryRow(ctx,
		`SELECT (SELECT count(*) FROM clicks      WHERE tenant_id = $1),
		        (SELECT count(*) FROM conversions WHERE tenant_id = $1 AND status = 'approved'),
		        (SELECT COALESCE(sum(amount), 0)::float8 FROM ledger_entries WHERE tenant_id = $1)`,
		t.ID).Scan(&d.Clicks, &d.Convs, &d.Payout)
	if err != nil {
		httpError(w, err)
		return
	}

	rows, err := a.db.Query(ctx,
		`SELECT o.name, o.status,
		        (SELECT count(*) FROM clicks c WHERE c.offer_id = o.id),
		        (SELECT count(*) FROM conversions v WHERE v.offer_id = o.id AND v.status = 'approved'),
		        (SELECT COALESCE(sum(v.payout), 0)::float8 FROM conversions v WHERE v.offer_id = o.id AND v.status = 'approved')
		   FROM offers o WHERE o.tenant_id = $1 ORDER BY o.id`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	for rows.Next() {
		var s offerStat
		if err := rows.Scan(&s.Name, &s.Status, &s.Clicks, &s.Convs, &s.Payout); err != nil {
			rows.Close()
			httpError(w, err)
			return
		}
		d.Offers = append(d.Offers, s)
	}
	rows.Close()

	d.Affs, err = a.queryAffiliates(ctx, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	a.render(w, r, t, "dashboard", "Dashboard", d)
}

func (a *App) queryAffiliates(ctx context.Context, tenantID int64) ([]affStat, error) {
	rows, err := a.db.Query(ctx,
		`SELECT af.id, af.name, af.email, af.status,
		        (SELECT count(*) FROM clicks c WHERE c.affiliate_id = af.id),
		        (SELECT count(*) FROM conversions v WHERE v.affiliate_id = af.id AND v.status = 'approved'),
		        (SELECT COALESCE(sum(l.amount), 0)::float8 FROM ledger_entries l WHERE l.affiliate_id = af.id)
		   FROM affiliates af WHERE af.tenant_id = $1 ORDER BY af.id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []affStat
	for rows.Next() {
		var s affStat
		if err := rows.Scan(&s.ID, &s.Name, &s.Email, &s.Status, &s.Clicks, &s.Convs, &s.Balance); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ----- Offers -----

type offerRow struct {
	ID                        int64
	Name, Product, Advertiser string
	Dest, Status              string
	Payout                    float64
}
type idName struct {
	ID   int64
	Name string
}

func (a *App) handleOffers(w http.ResponseWriter, r *http.Request, t *Tenant) {
	ctx := r.Context()
	var d struct {
		Offers   []offerRow
		Products []idName
	}
	rows, err := a.db.Query(ctx,
		`SELECT o.id, o.name, p.name, ad.name, o.destination_url, o.payout_amount::float8, o.status
		   FROM offers o
		   JOIN products p     ON p.id = o.product_id
		   JOIN advertisers ad ON ad.id = p.advertiser_id
		  WHERE o.tenant_id = $1 ORDER BY o.id`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	for rows.Next() {
		var x offerRow
		if err := rows.Scan(&x.ID, &x.Name, &x.Product, &x.Advertiser, &x.Dest, &x.Payout, &x.Status); err != nil {
			rows.Close()
			httpError(w, err)
			return
		}
		d.Offers = append(d.Offers, x)
	}
	rows.Close()

	d.Products, err = a.queryIDNames(ctx, `SELECT id, name FROM products WHERE tenant_id = $1 ORDER BY id`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	a.render(w, r, t, "offers", "Offers", d)
}

func (a *App) queryIDNames(ctx context.Context, sql string, tenantID int64) ([]idName, error) {
	rows, err := a.db.Query(ctx, sql, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []idName
	for rows.Next() {
		var x idName
		if err := rows.Scan(&x.ID, &x.Name); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (a *App) handleOfferCreate(w http.ResponseWriter, r *http.Request, t *Tenant) {
	productID, err1 := strconv.ParseInt(r.FormValue("product_id"), 10, 64)
	payout, err2 := strconv.ParseFloat(r.FormValue("payout"), 64)
	name, dest := strings.TrimSpace(r.FormValue("name")), strings.TrimSpace(r.FormValue("dest"))
	if err1 != nil || err2 != nil || payout < 0 || name == "" || dest == "" {
		redirectMsg(w, r, "/admin/offers", "ข้อมูลไม่ถูกต้อง")
		return
	}
	// เช็คว่า product เป็นของ tenant นี้จริง (กันข้าม tenant)
	tag, err := a.db.Exec(r.Context(),
		`INSERT INTO offers (tenant_id, product_id, name, destination_url, payout_amount)
		 SELECT $1, p.id, $3, $4, $5::float8 FROM products p WHERE p.id = $2 AND p.tenant_id = $1`,
		t.ID, productID, name, dest, payout)
	if err != nil {
		httpError(w, err)
		return
	}
	if tag.RowsAffected() == 0 {
		redirectMsg(w, r, "/admin/offers", "ไม่พบ product")
		return
	}
	redirectMsg(w, r, "/admin/offers", "เพิ่ม offer แล้ว")
}

// ----- Affiliates -----

func (a *App) handleAffiliates(w http.ResponseWriter, r *http.Request, t *Tenant) {
	affs, err := a.queryAffiliates(r.Context(), t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	a.render(w, r, t, "affiliates", "Affiliates", struct{ Affs []affStat }{affs})
}

func (a *App) handleAffiliateCreate(w http.ResponseWriter, r *http.Request, t *Tenant) {
	name, email := strings.TrimSpace(r.FormValue("name")), strings.TrimSpace(r.FormValue("email"))
	if name == "" || email == "" {
		redirectMsg(w, r, "/admin/affiliates", "ข้อมูลไม่ถูกต้อง")
		return
	}
	_, err := a.db.Exec(r.Context(),
		`INSERT INTO affiliates (tenant_id, name, email) VALUES ($1,$2,$3)`, t.ID, name, email)
	if err != nil {
		httpError(w, err)
		return
	}
	redirectMsg(w, r, "/admin/affiliates", "เพิ่ม affiliate แล้ว")
}

// ----- Tracking links -----

func (a *App) handleLinks(w http.ResponseWriter, r *http.Request, t *Tenant) {
	ctx := r.Context()
	type linkRow struct{ Affiliate, Offer, URL string }
	var d struct {
		Links     []linkRow
		Affs      []idName
		OfferOpts []idName
	}
	rows, err := a.db.Query(ctx,
		`SELECT af.name, o.name, l.short_code
		   FROM tracking_links l
		   JOIN affiliates af ON af.id = l.affiliate_id
		   JOIN offers o      ON o.id = l.offer_id
		  WHERE l.tenant_id = $1 ORDER BY l.id`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	for rows.Next() {
		var x linkRow
		var code string
		if err := rows.Scan(&x.Affiliate, &x.Offer, &code); err != nil {
			rows.Close()
			httpError(w, err)
			return
		}
		x.URL = "http://" + r.Host + "/c/" + code
		d.Links = append(d.Links, x)
	}
	rows.Close()

	if d.Affs, err = a.queryIDNames(ctx, `SELECT id, name FROM affiliates WHERE tenant_id = $1 ORDER BY id`, t.ID); err != nil {
		httpError(w, err)
		return
	}
	if d.OfferOpts, err = a.queryIDNames(ctx, `SELECT id, name FROM offers WHERE tenant_id = $1 AND status = 'active' ORDER BY id`, t.ID); err != nil {
		httpError(w, err)
		return
	}
	a.render(w, r, t, "links", "Tracking links", d)
}

func (a *App) handleLinkCreate(w http.ResponseWriter, r *http.Request, t *Tenant) {
	affID, err1 := strconv.ParseInt(r.FormValue("affiliate_id"), 10, 64)
	offerID, err2 := strconv.ParseInt(r.FormValue("offer_id"), 10, 64)
	if err1 != nil || err2 != nil {
		redirectMsg(w, r, "/admin/links", "ข้อมูลไม่ถูกต้อง")
		return
	}
	for i := 0; i < 5; i++ {
		tag, err := a.db.Exec(r.Context(),
			`INSERT INTO tracking_links (tenant_id, affiliate_id, offer_id, short_code)
			 SELECT $1, af.id, o.id, $4
			   FROM affiliates af, offers o
			  WHERE af.id = $2 AND af.tenant_id = $1 AND o.id = $3 AND o.tenant_id = $1
			 ON CONFLICT (short_code) DO NOTHING`,
			t.ID, affID, offerID, newShortCode())
		if err != nil {
			httpError(w, err)
			return
		}
		if tag.RowsAffected() == 1 {
			redirectMsg(w, r, "/admin/links", "สร้างลิงก์แล้ว")
			return
		}
		// ถ้าไม่ได้แถวเลย อาจเป็นเพราะ affiliate/offer ไม่ใช่ของ tenant นี้ หรือรหัสชน -> ลองใหม่
	}
	redirectMsg(w, r, "/admin/links", "สร้างลิงก์ไม่สำเร็จ (ตรวจ affiliate/offer)")
}

// ----- Clicks / Conversions -----

func fmtTS(ts time.Time) string { return ts.UTC().Format("2006-01-02 15:04:05") }

func (a *App) handleClicks(w http.ResponseWriter, r *http.Request, t *Tenant) {
	type clickRow struct {
		TS, ClickID, Affiliate, Offer, IP, ConvStatus, PostbackURL string
	}
	var d struct{ Clicks []clickRow }
	rows, err := a.db.Query(r.Context(),
		`SELECT c.ts, c.click_id, af.name, o.name, c.ip,
		        COALESCE((SELECT string_agg(v.status, ',') FROM conversions v WHERE v.click_id = c.click_id), '-'),
		        ad.postback_secret
		   FROM clicks c
		   JOIN affiliates af  ON af.id = c.affiliate_id
		   JOIN offers o       ON o.id = c.offer_id
		   JOIN products p     ON p.id = o.product_id
		   JOIN advertisers ad ON ad.id = p.advertiser_id
		  WHERE c.tenant_id = $1 ORDER BY c.ts DESC LIMIT 50`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var x clickRow
		var ts time.Time
		var secret string
		if err := rows.Scan(&ts, &x.ClickID, &x.Affiliate, &x.Offer, &x.IP, &x.ConvStatus, &secret); err != nil {
			httpError(w, err)
			return
		}
		x.TS = fmtTS(ts)
		x.PostbackURL = "/postback?" + url.Values{
			"click_id": {x.ClickID},
			"order_id": {"TEST-" + randHex(3)},
			"secret":   {secret},
		}.Encode()
		d.Clicks = append(d.Clicks, x)
	}
	rows.Close()
	a.render(w, r, t, "clicks", "Clicks", d)
}

func (a *App) handleConversions(w http.ResponseWriter, r *http.Request, t *Tenant) {
	type convRow struct {
		TS, OrderID, ClickID, Affiliate, Offer, Status string
		Payout                                         float64
	}
	var d struct{ Convs []convRow }
	rows, err := a.db.Query(r.Context(),
		`SELECT v.ts, v.order_id, v.click_id, af.name, o.name, v.status, v.payout::float8
		   FROM conversions v
		   JOIN affiliates af ON af.id = v.affiliate_id
		   JOIN offers o      ON o.id = v.offer_id
		  WHERE v.tenant_id = $1 ORDER BY v.ts DESC LIMIT 50`, t.ID)
	if err != nil {
		httpError(w, err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var x convRow
		var ts time.Time
		if err := rows.Scan(&ts, &x.OrderID, &x.ClickID, &x.Affiliate, &x.Offer, &x.Status, &x.Payout); err != nil {
			httpError(w, err)
			return
		}
		x.TS = fmtTS(ts)
		d.Convs = append(d.Convs, x)
	}
	rows.Close()
	a.render(w, r, t, "conversions", "Conversions", d)
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	dbURL := getenv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/affiliate?sslmode=disable")
	port := getenv("PORT", "8080")

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("connect: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("ping database (ตรวจ DATABASE_URL และว่า Postgres รันอยู่): %v", err)
	}

	app := &App{db: pool}
	mux := http.NewServeMux()

	// tracking (ฝั่งที่ในระบบจริงจะแยกไปอยู่ VM1)
	mux.HandleFunc("GET /c/{code}", app.handleClick)
	mux.HandleFunc("GET /postback", app.handlePostback)
	mux.HandleFunc("GET /demo/landing", app.handleDemoLanding)

	// admin (ฝั่ง core ที่ในระบบจริงจะอยู่ VM2)
	mux.HandleFunc("GET /{$}", app.handleHome(port))
	mux.HandleFunc("GET /admin", app.admin(app.handleDashboard))
	mux.HandleFunc("GET /admin/offers", app.admin(app.handleOffers))
	mux.HandleFunc("POST /admin/offers", app.admin(app.handleOfferCreate))
	mux.HandleFunc("GET /admin/affiliates", app.admin(app.handleAffiliates))
	mux.HandleFunc("POST /admin/affiliates", app.admin(app.handleAffiliateCreate))
	mux.HandleFunc("GET /admin/links", app.admin(app.handleLinks))
	mux.HandleFunc("POST /admin/links", app.admin(app.handleLinkCreate))
	mux.HandleFunc("GET /admin/clicks", app.admin(app.handleClicks))
	mux.HandleFunc("GET /admin/conversions", app.admin(app.handleConversions))

	log.Printf("listening on http://localhost:%s  (brand-a.localhost:%s / brand-b.localhost:%s)", port, port, port)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}
