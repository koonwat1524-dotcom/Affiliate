#!/usr/bin/env bash
# สร้างฐานข้อมูล + ตาราง + ข้อมูลตัวอย่าง
# ใช้ตัวแปร libpq มาตรฐาน: PGHOST PGPORT PGUSER PGPASSWORD
#   ตัวอย่าง: PGHOST=localhost PGUSER=postgres PGPASSWORD=postgres ./setup.sh
# ล้างแล้วสร้างใหม่: RESET=1 ./setup.sh
set -euo pipefail
cd "$(dirname "$0")"

DB="${DB_NAME:-affiliate}"

if [ "${RESET:-0}" = "1" ]; then
  dropdb --if-exists "$DB"
fi

if ! createdb "$DB" 2>/dev/null; then
  echo "สร้างฐานข้อมูล '$DB' ไม่ได้ — อาจมีอยู่แล้ว หรือเชื่อมต่อ Postgres ไม่ได้"
  echo "ถ้ามีอยู่แล้วและอยากเริ่มใหม่: RESET=1 ./setup.sh"
  exit 1
fi

psql -v ON_ERROR_STOP=1 -q -d "$DB" -f schema.sql -f seed.sql >/dev/null
echo "พร้อมแล้ว: ฐานข้อมูล '$DB' มี schema + ข้อมูลตัวอย่าง (2 tenant)"
