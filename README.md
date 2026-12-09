# VaultDrive

A self-hosted, **MEGA-inspired encrypted cloud drive** backed by Google Drive, written in Go with an embedded PWA frontend and deployed as a hardened **distroless container** behind **Cloudflare Tunnel**.

## Screenshots

| Cloud Drive (Grid & Thumbnails)                             | Storage Breakdown & Duplicates                                            |
| ----------------------------------------------------------- | ------------------------------------------------------------------------- |
| ![VaultDrive Cloud Drive](docs/screenshots/cloud-drive.png) | ![VaultDrive Storage & Duplicates](docs/screenshots/storage-insights.png) |

| Vault Security, Sessions, Share Links & `rclone.conf`       |
| ----------------------------------------------------------- |
| ![VaultDrive Settings](docs/screenshots/vault-settings.png) |

---

## Architecture & Security Model

- **Encrypted at rest on Google Drive (`rclone crypt` compatible):**
  - **File contents:** Encrypted in 64 KiB **NaCl SecretBox** (`XSalsa20-Poly1305`) chunks using `rclone`'s exact `scrypt` key derivation (`N=16384, r=8, p=1`).
  - **File & folder names:** Encrypted with **EME-AES-256** (`standard` mode) so Google Drive sees neither file contents nor filenames.
  - **Zero lock-in:** Your Google Drive vault is 100% compatible with standard `rclone` (`rclone mount`, `rclone copy`, `rclone sync`). Export a ready-to-use `rclone.conf` snippet anytime from **Vault & Settings**.
  - **Passphrase never touches disk:** Your master passphrase is held only in memory while unlocked. Click **Lock Vault** to wipe it from memory.
- **Seekable Media Streaming (`HTTP 206 Partial Content`):**
  - Videos, audio, images, PDFs, and text files stream directly from Google Drive with instant scrubbing/seeking — only the requested 64 KiB encrypted blocks are fetched and decrypted on the fly.
- **Cloudflare Tunnel Friendly:**
  - Browser uploads larger than 32 MiB automatically stream in **32 MiB chunks** (`/api/upload/session`) straight through `rclone crypt` into Google Drive's resumable upload API — zero temp disk usage and well under Cloudflare's 100 MB per-request limit.
  - SSE streams send 25-second keepalives so Cloudflare Tunnel never drops idle connections.
- **Hardened Distroless Container:**
  - Single static Go binary (`CGO_ENABLED=0`) with embedded PWA assets (`go:embed`) running on `gcr.io/distroless/static-debian12:nonroot`.
  - Runs with `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, SELinux `:Z` volume mount (`vaultdrive-data:/data`), and a built-in `-healthcheck` flag.

---

## Deploying & Updating on `your-server`

The stack lives at `~/vaultdrive` on `your-server` and runs two containers via `podman-compose`:

- `vaultdrive_app_1` — the distroless VaultDrive Go server (no public ports exposed).
- `vaultdrive_tunnel_1` — `cloudflare/cloudflared:latest` forwarding `https://vault.example.com` → `http://app:8080` over the private `vaultnet` bridge.

### Initial Tunnel Setup (via `your-tunnel-host`)

```bash
# On your-tunnel-host (where ~/.cloudflared/cert.pem lives):
cloudflared tunnel create vaultdrive
cloudflared tunnel route dns vaultdrive vault.example.com
cloudflared tunnel token vaultdrive   # save as TUNNEL_TOKEN in your-server:~/vaultdrive/.env
```

### `your-server:~/vaultdrive/.env`

```env
BASE_URL=https://vault.example.com
PORT=8080
TUNNEL_TOKEN=<cloudflare-tunnel-token>
DRIVE_ROOT_FOLDER=VaultDrive
```

### Build, Deploy, or Update

```bash
# Sync code from your dev machine to your-server (preserves .env and /data volume):
rsync -av --delete --exclude '.git' --exclude '.env' --exclude 'data' ./ your-server:~/vaultdrive/

# Rebuild and restart on your-server:
ssh your-server 'cd ~/vaultdrive && podman-compose build app && podman-compose up -d --force-recreate'

# Check status & logs:
ssh your-server 'podman ps --filter name=vaultdrive && podman logs --tail 20 vaultdrive_app_1'
```

_(Recommended)_ Add a **Cloudflare Access** application policy in front of `vault.example.com` in Cloudflare Zero Trust so only your email can reach the web UI.

---

## Google Cloud OAuth Setup (One-Time)

1. In [Google Cloud Console](https://console.cloud.google.com/), enable the **Google Drive API**.
2. Under **Google Auth Platform → Audience** (OAuth consent screen):
   - While in **Testing** mode, add your Google account email under **Test users** and click **Save**.
3. Under **APIs & Services → Credentials**, create an **OAuth 2.0 Client ID** of type **Web application**:
   - **Authorized JavaScript origins:**
     ```text
     https://vault.example.com
     ```
   - **Authorized redirect URIs:**
     ```text
     https://vault.example.com/api/auth/google/callback
     http://127.0.0.1:53682/
     ```
     _(The second URI lets `rclone` reuse your own OAuth client and avoid `rclone`'s shared rate-limited client.)_
   - Click **Save** and wait ~1–3 minutes for Google to propagate changes.
4. Open **`https://vault.example.com`**, enter your Client ID & Client Secret, and click **Sign in with Google Drive**.

---

## Migrating Files from MEGA to Your Encrypted Google Drive

> **Why `rclone` instead of server-side MEGA login?**
> MEGA gates API logins from datacenter IPs (like `your-server`) with an `HTTP 402` (`X-Hashcash`) proof-of-work anti-bot challenge. Because VaultDrive uses the exact `rclone crypt` format, `rclone` can migrate your entire MEGA library straight into your encrypted Google Drive vault and every file will appear decrypted in VaultDrive immediately.

### 1. Add your MEGA remote

```bash
rclone config create mega mega user="YOUR_MEGA_EMAIL" pass="YOUR_MEGA_PASSWORD"
```

_(Or run `rclone config` interactively if you have MEGA 2FA enabled.)_

### 2. Add your Google Drive remote using your own OAuth client

```bash
rclone config create gdrive drive \
  client_id="YOUR_GOOGLE_CLIENT_ID" \
  client_secret="YOUR_GOOGLE_CLIENT_SECRET" \
  scope=drive
```

This opens your browser and authorizes `gdrive` without hitting `rclone`'s shared rate limit.

### 3. Add the encrypted `vaultdrive` remote

1. Open **`https://vault.example.com` → Vault & Settings → Generate rclone.conf** and copy the `[vaultdrive]` section.
2. Find your `rclone.conf` location and append the `[vaultdrive]` section to the bottom of it:
   ```bash
   rclone config file
   ```

### 4. Copy MEGA → Encrypted Google Drive

```bash
# Quick sanity check:
rclone lsd mega:
rclone lsd vaultdrive:

# Copy everything (safe to re-run; skips already-copied files):
rclone copy mega: vaultdrive: --progress
```

Refresh **`https://vault.example.com`** as files finish copying — they'll show up decrypted and ready to stream!

---

## Daily Use

- **Web App:** Open **`https://vault.example.com`**, unlock with your master passphrase, and browse/upload/stream like MEGA.
- **Mobile App (PWA):** Open **`https://vault.example.com`** on iOS or Android and tap **Add to Home Screen** / **Install app**.
- **Locking:** Click **Lock Vault** in the sidebar when finished to clear the decryption key from server memory.
- **Passphrase Recovery:** Keep your master passphrase (and optional salt) in your password manager — it is never saved on `your-server`.

---

## Local Development & Testing

```bash
# Run unit tests (rclone crypt stream round-trip, byte-range seeking, EME filenames)
go test -v ./...

# Run locally on http://localhost:8080
go run ./cmd/vaultdrive
```
