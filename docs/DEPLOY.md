# Triển khai (CI/CD → VPS qua Docker)

Luồng deploy tự động: push lên `develop` → CI build Docker image multi-arch,
publish lên **GHCR** → SSH vào VPS, `docker compose pull` ảnh mới và `up -d`
lại container. Chỉ `develop` mới deploy; các branch/tag khác không build.

```
push develop ─┬─ test (vet + go test -race)
              ├─ build (binary linux/amd64)
              ├─ docker  → publish ghcr.io/<owner>/cmdcode2api:develop
              └─ deploy  → SSH vào VPS → docker compose pull && up -d
```

File liên quan:

- `.github/workflows/ci.yml` — job `docker` (publish GHCR) và `deploy` (SSH).
- `docker-compose.prod.yml` — compose chạy trên VPS, image lấy từ biến `IMAGE`.
- `Dockerfile` — build static binary → debian-slim (kèm `kiro-cli`), dữ liệu ở `/data`.
  Muốn dùng model `kiro/*`, tạo secret `KIRO_API_KEY` (xem mục 2).

## 1. Điều kiện trên VPS

Cần cài sẵn một lần:

- Docker Engine + plugin `docker compose` (v2).
- Một thư mục triển khai, ví dụ `/srv/cmdcode2api`, user deploy có quyền ghi và
  chạy được `docker` (nằm trong group `docker` hoặc dùng sudo-less setup).
- Docker network **`proxy-caddy`** của reverse proxy Caddy. `docker-compose.prod.yml`
  khai báo nó là `external`, nên container tự tham gia network này mỗi lần
  deploy (thay cho lệnh tay `docker network connect proxy-caddy cmdcode2api`,
  vốn bị mất khi deploy tạo lại container). Caddy gọi gateway qua
  `cmdcode2api:11434`. Compose không tạo network này: nếu chưa có thì
  `docker compose up` báo lỗi `network proxy-caddy declared as external, but
  could not be found`.

```bash
# trên VPS, chạy một lần
sudo mkdir -p /srv/cmdcode2api/data
sudo chown -R "$USER" /srv/cmdcode2api
```

Thư mục `./data` giữ `config.yaml` và `usage.json`, tồn tại qua mỗi lần thay
container nên không mất account/key/usage.

## 2. GitHub Secrets cần tạo

Tạo tại **Settings → Secrets and variables → Actions → New repository secret**:

| Secret | Ý nghĩa | Ví dụ |
|--------|---------|-------|
| `VPS_HOST` | IP hoặc hostname VPS | `203.0.113.10` |
| `VPS_USER` | user SSH | `deploy` |
| `VPS_SSH_KEY` | **private key** SSH (toàn bộ nội dung) | `-----BEGIN OPENSSH PRIVATE KEY----- …` |
| `VPS_PORT` | cổng SSH | `22` |
| `VPS_PATH` | thư mục triển khai trên VPS | `/srv/cmdcode2api` |
| `GHCR_USERNAME` | username GitHub (chủ package) | `ducnm9` |
| `GHCR_TOKEN` | PAT (classic) scope `read:packages` | `ghp_…` |
| `KIRO_API_KEY` | *(tùy chọn)* API key Kiro; có secret này thì bật model `kiro/*` | `ksk_…` |

`KIRO_API_KEY` được job deploy ghi vào `.env` trên VPS (quyền `600`) kèm
`KIRO_ENABLED=true`. `.env` bị ghi lại mỗi lần deploy, nên **đừng sửa tay** file
này trên VPS: đổi hoặc xóa secret rồi deploy lại. Không có secret thì Kiro tắt.

Image đặt `KIRO_HOME_DIR=/data/kiro-home`, nên runtime ~420 MB của kiro-cli nằm
trong `./data/kiro-home` trên VPS và được giữ qua các lần deploy (chỉ lần đầu
phải giải nén). Gateway cũng giữ sẵn 1 process kiro-cli (khoảng 350–400 MB RAM)
để request Kiro khỏi tốn ~3,5s khởi động. Đặt `kiro.prewarm: 0` trong
`config.yaml` để tắt nếu VPS thiếu RAM. Thời gian từng bước xem trong log:
`docker compose logs cmdcode2api | grep KIRO`.

Muốn Kiro tự dùng tool có sẵn (shell, đọc/ghi file, fetch web) và tự duyệt mọi
permission, giống `kiro-cli --trust-all-tools`, thì tạo **repository variable**
(không phải secret) `KIRO_TRUST_ALL_TOOLS` = `true` trong *Settings → Secrets
and variables → Actions → Variables*, rồi deploy lại. Job deploy sẽ ghi
`KIRO_TRUST_ALL_TOOLS=true` vào `.env`. Cách khác: đặt `kiro.trust_all_tools:
true` trong `config.yaml`. Lưu ý: lệnh chạy **bên trong container trên VPS**
với quyền của gateway, và ai có client key cũng dùng được. Chỉ bật khi client
là người tin cậy. Log khởi động có dòng `[WARN] kiro trust_all_tools is on`.

Mỗi request Kiro bị giới hạn 30 phút theo mặc định. Muốn đổi thì tạo
repository variable `KIRO_TIMEOUT_SECONDS` (số giây, ví dụ `3600`) rồi deploy
lại; job deploy ghi nó vào `.env`. `kiro.timeout_seconds` trong `config.yaml`
vẫn được ưu tiên. Request quá giờ trả lỗi `kiro_timeout` thay vì
`kiro stream error` chung chung.

Vì GHCR package để **private**, VPS phải `docker login ghcr.io` trước khi pull —
đó là lý do cần `GHCR_USERNAME` + `GHCR_TOKEN`. Token chỉ cần quyền đọc package.

### Tạo khóa SSH cho deploy

Nên dùng một cặp khóa **riêng cho CI** thay vì khóa cá nhân:

```bash
# trên máy bạn
ssh-keygen -t ed25519 -C "ci-deploy-cmdcode2api" -f ci_deploy_key
# đưa public key lên VPS
ssh-copy-id -i ci_deploy_key.pub deploy@<VPS_HOST>
# dán nội dung ci_deploy_key (private) vào secret VPS_SSH_KEY
```

### Tạo PAT đọc GHCR

GitHub → **Settings → Developer settings → Personal access tokens → Tokens
(classic)** → tạo token scope `read:packages`. Dán vào `GHCR_TOKEN`.

## 3. Khởi động lần đầu

Lần deploy đầu, `./data` trống nên container tự sinh `config.yaml` và in
`api_key` + `admin_password` **một lần** ra log:

```bash
# trên VPS
cd /srv/cmdcode2api
docker compose logs --no-log-prefix cmdcode2api | head -40
```

Ghi lại `admin_password`, mở WebUI `http://<VPS_HOST>:11434/webui`, vào tab
**Accounts** dán key Command Code (hoặc thêm qua OAuth). Trước khi có account,
chat trả `503`.

OAuth callback lắng nghe `127.0.0.1` bên trong container nên nếu dùng `--oauth`
phải chạy với host network:

```bash
docker compose run --rm --network host cmdcode2api --oauth
```

Hoặc cấu hình account ở nơi khác rồi copy `config.yaml` vào `./data/`.

## 4. Deploy thủ công (khi cần)

```bash
# trên VPS
cd /srv/cmdcode2api
echo "<GHCR_TOKEN>" | docker login ghcr.io -u <GHCR_USERNAME> --password-stdin
printf 'IMAGE=%s\n' "ghcr.io/ducnm9/cmdcode2api:develop" > .env
docker compose pull && docker compose up -d
docker logout ghcr.io
```

## 5. Khi nào deploy chạy

Chỉ **push lên `develop`** mới build image và deploy:

- Push `develop` → publish image `:develop` → deploy tự động lên VPS.
- Pull request → chỉ chạy test (`vet` + `go test`), không build image, không deploy.
- `master` và các branch/tag khác → **không** build, không deploy (tiết kiệm tài nguyên; `master` chỉ phản chiếu upstream).

Mỗi lần build develop còn tạo thêm tag bất biến `:sha-<commit>` để rollback.

## 6. Rollback

Deploy không giữ bản cũ tự động. Để quay lại một phiên bản đã publish:

```bash
# trên VPS
cd /srv/cmdcode2api
printf 'IMAGE=%s\n' "ghcr.io/ducnm9/cmdcode2api:sha-<commit>" > .env
docker compose pull && docker compose up -d
```

Các tag `sha-<commit>` do CI tạo sẵn cho mỗi lần build (xem `docker/metadata-action`).
