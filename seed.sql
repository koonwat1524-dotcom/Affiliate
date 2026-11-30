-- ข้อมูลตัวอย่าง: 2 tenant (แบรนด์ A และ B) แยกข้อมูลจากกันโดยสมบูรณ์

INSERT INTO tenants (id, name, slug) VALUES
    (1, 'Brand A Network', 'brand-a'),
    (2, 'Brand B Network', 'brand-b');

-- เปิดด้วย http://brand-a.localhost:8080 (เบราว์เซอร์ส่วนใหญ่ resolve *.localhost ให้เอง)
INSERT INTO tenant_domains (tenant_id, domain) VALUES
    (1, 'brand-a.localhost'),
    (2, 'brand-b.localhost');

INSERT INTO advertisers (id, tenant_id, name, postback_secret) VALUES
    (1, 1, 'ShopThai Co.',  'secretA1'),
    (2, 2, 'GadgetHub Ltd.', 'secretB1');

INSERT INTO affiliates (id, tenant_id, name, email) VALUES
    (1, 1, 'Somchai Blogger', 'somchai@example.com'),
    (2, 1, 'Malee Reviewer',  'malee@example.com'),
    (3, 2, 'Nok Influencer',  'nok@example.com');

INSERT INTO products (id, tenant_id, advertiser_id, name, description) VALUES
    (1, 1, 1, 'Premium Skincare Set', 'ชุดบำรุงผิวหน้า'),
    (2, 1, 1, 'Running Shoes',        'รองเท้าวิ่ง'),
    (3, 2, 2, 'Wireless Earbuds',     'หูฟังไร้สาย');

-- destination_url ขึ้นต้นด้วย / = หน้าจำลองของ advertiser ที่อยู่ในแอปนี้เอง (/demo/landing)
INSERT INTO offers (id, tenant_id, product_id, name, destination_url, payout_amount) VALUES
    (1, 1, 1, 'Skincare CPS 120 THB',   '/demo/landing?product=skincare&click_id={click_id}', 120),
    (2, 1, 2, 'Running Shoes CPS 250 THB', '/demo/landing?product=shoes&click_id={click_id}',   250),
    (3, 2, 3, 'Earbuds CPS 80 THB',     '/demo/landing?product=earbuds&click_id={click_id}',  80);

INSERT INTO tracking_links (tenant_id, affiliate_id, offer_id, short_code) VALUES
    (1, 1, 1, 'skin01'),
    (1, 2, 2, 'shoe01'),
    (2, 3, 3, 'bud001');

-- ตั้ง sequence ให้ต่อจาก id ที่ใส่เอง
SELECT setval('tenants_id_seq',     (SELECT max(id) FROM tenants));
SELECT setval('advertisers_id_seq', (SELECT max(id) FROM advertisers));
SELECT setval('affiliates_id_seq',  (SELECT max(id) FROM affiliates));
SELECT setval('products_id_seq',    (SELECT max(id) FROM products));
SELECT setval('offers_id_seq',      (SELECT max(id) FROM offers));
