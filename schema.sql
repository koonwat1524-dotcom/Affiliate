-- Schema สำหรับ White-label Affiliate Platform (เวอร์ชันเดโม)
-- ทุกตารางที่เป็นข้อมูลของลูกค้า (tenant) จะมี tenant_id เสมอ

CREATE TABLE tenants (
    id         BIGSERIAL PRIMARY KEY,
    name       TEXT        NOT NULL,
    slug       TEXT        NOT NULL UNIQUE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- โดเมนของแต่ละ tenant (ใช้แยก tenant จาก Host header)
CREATE TABLE tenant_domains (
    id        BIGSERIAL PRIMARY KEY,
    tenant_id BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    domain    TEXT   NOT NULL UNIQUE
);

-- เจ้าของสินค้า / แบรนด์ที่จ้าง affiliate โปรโมท
CREATE TABLE advertisers (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name            TEXT   NOT NULL,
    postback_secret TEXT   NOT NULL
);

-- ผู้โปรโมท (publisher)
CREATE TABLE affiliates (
    id         BIGSERIAL PRIMARY KEY,
    tenant_id  BIGINT      NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    name       TEXT        NOT NULL,
    email      TEXT        NOT NULL,
    status     TEXT        NOT NULL DEFAULT 'active',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE products (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    advertiser_id BIGINT NOT NULL REFERENCES advertisers(id) ON DELETE CASCADE,
    name          TEXT   NOT NULL,
    description   TEXT   NOT NULL DEFAULT ''
);

-- Offer = ข้อเสนอที่ affiliate เอาไปโปรโมท (เงื่อนไขค่าตอบแทน + URL ปลายทาง)
CREATE TABLE offers (
    id              BIGSERIAL PRIMARY KEY,
    tenant_id       BIGINT         NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    product_id      BIGINT         NOT NULL REFERENCES products(id) ON DELETE CASCADE,
    name            TEXT           NOT NULL,
    destination_url TEXT           NOT NULL,  -- ใส่ {click_id} {sub1} ได้
    payout_amount   NUMERIC(12, 4) NOT NULL DEFAULT 0,
    currency        TEXT           NOT NULL DEFAULT 'THB',
    status          TEXT           NOT NULL DEFAULT 'active',
    created_at      TIMESTAMPTZ    NOT NULL DEFAULT now()
);
CREATE INDEX offers_tenant_status_idx ON offers (tenant_id, status);

-- ลิงก์ติดตามของ affiliate แต่ละคนต่อ offer
CREATE TABLE tracking_links (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    BIGINT      NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    affiliate_id BIGINT      NOT NULL REFERENCES affiliates(id) ON DELETE CASCADE,
    offer_id     BIGINT      NOT NULL REFERENCES offers(id) ON DELETE CASCADE,
    short_code   TEXT        NOT NULL UNIQUE,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- คลิกดิบ (ของจริงจะย้ายไป ClickHouse; เดโมเก็บใน Postgres ก่อน)
CREATE TABLE clicks (
    click_id     TEXT PRIMARY KEY,
    tenant_id    BIGINT      NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    link_id      BIGINT      NOT NULL REFERENCES tracking_links(id) ON DELETE CASCADE,
    affiliate_id BIGINT      NOT NULL,
    offer_id     BIGINT      NOT NULL,
    ts           TIMESTAMPTZ NOT NULL DEFAULT now(),
    ip           TEXT        NOT NULL DEFAULT '',
    user_agent   TEXT        NOT NULL DEFAULT '',
    referrer     TEXT        NOT NULL DEFAULT '',
    sub1         TEXT        NOT NULL DEFAULT '',
    sub2         TEXT        NOT NULL DEFAULT '',
    sub3         TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX clicks_tenant_ts_idx    ON clicks (tenant_id, ts DESC);
CREATE INDEX clicks_offer_idx        ON clicks (offer_id);
CREATE INDEX clicks_affiliate_idx    ON clicks (affiliate_id);

-- Conversion จาก postback ของ advertiser
-- UNIQUE (tenant_id, click_id, order_id) ทำให้ postback ซ้ำไม่ถูกนับสองครั้ง (idempotent)
CREATE TABLE conversions (
    id           BIGSERIAL PRIMARY KEY,
    tenant_id    BIGINT         NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    click_id     TEXT           NOT NULL REFERENCES clicks(click_id) ON DELETE CASCADE,
    affiliate_id BIGINT         NOT NULL,
    offer_id     BIGINT         NOT NULL,
    order_id     TEXT           NOT NULL,
    status       TEXT           NOT NULL DEFAULT 'approved', -- approved | pending | rejected
    payout       NUMERIC(12, 4) NOT NULL DEFAULT 0,
    ts           TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, click_id, order_id)
);
CREATE INDEX conversions_tenant_ts_idx ON conversions (tenant_id, ts DESC);
CREATE INDEX conversions_offer_idx     ON conversions (offer_id);

-- บัญชีรายได้ (append-only: ห้ามแก้/ลบ ให้เพิ่มรายการกลับรายการแทน)
CREATE TABLE ledger_entries (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT         NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    affiliate_id  BIGINT         NOT NULL REFERENCES affiliates(id) ON DELETE CASCADE,
    conversion_id BIGINT         REFERENCES conversions(id) ON DELETE SET NULL,
    type          TEXT           NOT NULL, -- earning | reversal | payout | adjustment
    amount        NUMERIC(12, 4) NOT NULL,
    ts            TIMESTAMPTZ    NOT NULL DEFAULT now()
);
CREATE INDEX ledger_affiliate_idx ON ledger_entries (tenant_id, affiliate_id);
