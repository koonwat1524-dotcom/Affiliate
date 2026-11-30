# White-label Affiliate Platform — เดโมรันบน localhost

เดโมเล็กๆ (Go + PostgreSQL, UI เรียบง่ายมาก) ไว้ดูว่าระบบทำงานยังไง:
**คลิก → บันทึก → redirect → postback → conversion → ยอดเงินเข้า ledger**
และ **หลาย tenant (white-label) แยกกันด้วยโดเมน** ในแอปเดียว

## สิ่งที่ต้องมี
- Go 1.24+
- PostgreSQL 16 (หรือ Docker ใช้ `docker-compose.yml` ที่แนบมา)
- เบราว์เซอร์ที่ resolve `*.localhost` ได้ (Chrome / Edge / Firefox ได้หมด)

## วิธีรัน

```bash
# 1) ฐานข้อมูล — เลือกอย่างใดอย่างหนึ่ง
docker compose up -d                       # (ก) ใช้ Docker: ได้ Postgres + ข้อมูลตัวอย่างให้เลย
# หรือ
PGHOST=localhost PGUSER=postgres PGPASSWORD=postgres ./setup.sh   # (ข) ใช้ Postgres ที่มีอยู่

# 2) รันเซิร์ฟเวอร์ (ครั้งแรกจะดาวน์โหลด pgx ต้องมีอินเทอร์เน็ต)
go mod tidy
go run .
```

ถ้า Postgres ของคุณใช้ user/รหัสผ่าน/พอร์ตอื่น ให้ตั้ง `DATABASE_URL`:

```bash
DATABASE_URL="postgres://USER:1234@localhost:5432/affiliate?sslmode=disable" go run .
```
'set DATABASE_URL=postgres://postgres:1234@localhost:5432/affiliate?sslmode=disable'

เปลี่ยนพอร์ตด้วย `PORT=9000 go run .` (ค่าเริ่มต้น 8080)

## ลองเล่นตามลำดับ

1. เปิด http://localhost:8080 แล้วเลือก tenant หรือเปิดตรงๆ:
   - **http://brand-a.localhost:8080/admin** (Brand A Network)
   - **http://brand-b.localhost:8080/admin** (Brand B Network)
   สองฝั่งเห็นข้อมูลของตัวเองเท่านั้น ลองสลับดู
2. หน้า **Tracking links** → กดลิงก์ (เช่น `http://brand-a.localhost:8080/c/skin01`)
   ระบบจะบันทึกคลิก แล้ว redirect ไปหน้า advertiser จำลอง
   (ต่อท้าย `?sub1=abc` ได้ เพื่อดูการเก็บ sub-id)
3. ในหน้า advertiser จำลอง กด **จำลองการซื้อสินค้า** → เป็นการยิง `/postback`
   เหมือนที่ระบบ advertiser จริงจะทำ
4. กลับไปดู **Dashboard / Clicks / Conversions** — เห็นคลิก, conversion และยอดคงเหลือของ affiliate
5. ลองกดยิง postback ซ้ำจากหน้า **Clicks** ด้วย `order_id` เดิม → ได้ `DUPLICATE` ไม่ถูกนับซ้ำ
6. ลองสร้าง Offer / Affiliate / Tracking link ใหม่ผ่านฟอร์มในหน้า admin

### Postback API

```
GET /postback?click_id=...&order_id=...&secret=...[&payout=...][&status=approved|pending|rejected]
```
- `secret` ต้องตรงกับ `postback_secret` ของ advertiser เจ้าของ offer (ข้อมูลตัวอย่าง: `secretA1` / `secretB1`)
- `order_id` + `click_id` เดิมส่งซ้ำได้ ระบบไม่นับซ้ำ (idempotent)
- เฉพาะ `approved` เท่านั้นที่เข้า ledger เป็นรายได้

## โครงสร้างไฟล์

| ไฟล์ | หน้าที่ |
|---|---|
| `schema.sql` | ตารางทั้งหมด (ทุกตารางข้อมูลลูกค้ามี `tenant_id`) |
| `seed.sql` | ข้อมูลตัวอย่าง 2 tenant |
| `main.go` | เซิร์ฟเวอร์: tracking, postback, หน้า admin |
| `setup.sh` | สร้าง DB + โหลด schema/seed (`RESET=1` เพื่อล้างใหม่) |
| `docker-compose.yml` | Postgres 16 พร้อมข้อมูลตัวอย่าง |

## เดโมนี้ตัดอะไรออกไป (เทียบกับแผนจริง)

| เดโม | ของจริง |
|---|---|
| ทุกอย่างอยู่ในโปรเซสเดียว | แยก tracker (VM1) กับ core (VM2) |
| คลิกเขียนลง Postgres ตรงๆ ทุกครั้ง | buffer ด้วย Redis Streams แล้ว batch insert ลง ClickHouse |
| ดึง offer จาก DB ทุกคลิก | cache ใน memory/Redis ของ tracker |
| ไม่มี login, ไม่มี role | auth + role (owner/admin/affiliate/advertiser) |
| โดเมน `*.localhost` | custom domain + SSL อัตโนมัติ (Caddy) |
| ไม่มี fraud filter, cap, targeting | มี rule ตรวจ bot/ซ้ำ, cap รายวัน, geo/device |

โครงสร้างตาราง (tenant, offer, tracking_link, click, conversion, ledger) ถูกออกแบบให้ตรงกับแผน
จึงต่อยอดไปเป็นสถาปัตยกรรมจริงได้โดยไม่ต้องรื้อ
