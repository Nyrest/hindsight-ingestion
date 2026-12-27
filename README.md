<div align="center">
  <h1>🧠 Hindsight Ingestion</h1>
  <p>Keep your notes and files in sync with Hindsight, automatically.</p>
</div>

<p align="center">
<img src="https://ghcr-badge.egpl.dev/Nyrest/hindsight-ingestion/latest_tag" alt="Latest tag"> 
  <img src="https://ghcr-badge.egpl.dev/Nyrest/hindsight-ingestion/size" alt="Image size"> 
</p>

Sync **Notion, SiYuan, DeepWiki, S3, WebDAV, calendars, email, Steam, Google People, Google Drive, OneDrive, Git and local files** into [Hindsight](https://github.com/hindsightai/hindsight) memory banks or knowledge banks. Self-host with Docker and manage everything from the WebUI.

<p align="center">
  <a href="#-features">Features</a> · <a href="#-supported-sources">Sources</a> · <a href="#-quick-start">Quick start</a> · <a href="#-usage">Usage</a> · <a href="#-configuration">Configuration</a> · <a href="#-development">Development</a>
</p>

<p align="center">
  <img src="docs/hero.jpg" alt="Hindsight Ingestion task dashboard" width="600">
</p>

## ✨ Learn more about this project in 2 minutes

https://github.com/user-attachments/assets/1944b647-b06f-420f-a5ba-4f1b633a871e

## ✨ Features

- ⚡ **Incremental sync** — Fetch source changes where supported and skip unchanged items during ingestion.
- 🌐 **Multiple sources, one memory hub** — Bring Notion, SiYuan, S3, WebDAV, Google Drive, OneDrive and local files into Hindsight. Route each task to the bank you choose.
- 🖼️ **Multimodal ingestion** — Sync text, documents and multimodal files from S3, WebDAV, Google Drive, OneDrive and local storage into Hindsight.
- 🔄 **Stay in sync, deletions included** — Clean up documents when source items disappear or leave your sync scope. Incomplete scans never treat missing items as deletions.
- 🚀 **Streaming file ingestion** — Stream files directly into Hindsight without loading entire uploads into memory. Export Google Docs, Sheets and Slides as Markdown, CSV and PDF.
- 🎛️ **Your sync, your rules** — Combine filters, file types, retain strategies, tags and metadata. Set a schedule for every task, or run on demand.
- 📄 **Post-processing** — Call Unstructured, Kreuzberg, Docling, MinerU or custom http API or JavaScript code to process and enrich your ingested content.
- 🛡️ **Built to recover** — Persisted checkpoints and operation retries recover from failures and restarts. Overlap protection keeps each task from running twice at once.
- 🧪 **Preview and trace every change** — Dry-run shows planned changes before ingestion. Follow real runs through sync counters, Hindsight operations and detailed logs.
- 🔐 **Self-hosted, secrets encrypted** — Deploy with Docker, encrypt credentials with AES-256-GCM, and choose SQLite, PostgreSQL or MySQL for persistent storage.
- 🌍 **Localized interface** — Built-in multi-language WebUI supporting 14 locales with automatic browser detection and seamless switching.
- 🪶 **Lightweight** — ~18 MB minimal musl-based Docker image, ~20 MB idle RAM usage.

## 🔌 Supported Sources

| Source | Text | Multimodal | Incremental Sync | Use Cases |
| :--- | :---: | :---: | :---: | :--- |
| **Notion** | ✅ | ✅ | ✅ | Databases or pages with optional subpages, PRDs, engineering wikis, meeting notes |
| **SiYuan** | ✅ | ✅ | ✅ | Personal notes, academic research, linked Zettelkasten, offline docs |
| **S3 / S3-compatible storage** | ✅ | ✅ | ✅ | Enterprise document archives, data lakes, multimodal buckets, pipeline artifacts |
| **WebDAV** | ✅ | ✅ | ✅ | NAS storage (Synology/QNAP/Nextcloud), Obsidian & Zotero vaults |
| **WebCAL** | ✅ | — | ✅ | iCalendar events, todo tasks |
| **CalDAV** | ✅ | — | — | Calendar collections, events and to-dos |
| **Steam** | ✅ | — | ✅ | Player profile, game library, playtime and achievements |
| **Email (IMAP)** | ✅ | — | ✅ | Email conversations, inbox indexing |
| **Google Drive** | ✅ | ✅ | ✅ | Google Workspace collaboration (Docs, Sheets, Slides), shared team drives |
| **Google People** | ✅ | — | ✅ | Saved contacts, people and organizations, relationships and contact notes |
| **OneDrive** | ✅ | ✅ | ✅ | Microsoft 365 workspaces, Office files (Word, Excel, PPT), SharePoint folders |
| **File System** | ✅ | ✅ | ✅ | Local source code repos, developer specs, local Obsidian/Logseq vaults |
| **SQL** | ✅ | — | — | Data analysis, reporting from query results |
| **DeepWiki** | ✅ | — | — | Public repository documentation |
| **FTP / FTPS / SFTP** | ✅ | ✅ | ✅ | Remote files, shared folders |
| **Git** | ✅ | ✅ | ✅ | Codebase Wiki, repo documentation, file sync |
| **Cloudflare Browser Run (Web scraping)** | ✅ | — | ✅ | Online documentation, API references, blogs, public help centers & FAQs |

✅ Supported · — Unavailable

### Local files in Docker

Add a read-only directory mount to the service in [docker-compose.yml](docker-compose.yml):

```yaml
volumes:
  - hindsight-ingestion-data:/data
  - /path/on/host:/sources/documents:ro
```

## 🚀 Quick start

You need **Docker with Compose**, an existing **Hindsight instance**, and access to a source below.

### 1. Download and configure

Create a deployment folder and download the two configuration files:

```bash
mkdir hindsight-ingestion
cd hindsight-ingestion
curl -fLo docker-compose.yml https://raw.githubusercontent.com/Nyrest/hindsight-ingestion/main/docker-compose.yml
curl -fLo .env https://raw.githubusercontent.com/Nyrest/hindsight-ingestion/main/.env.example
```

Edit `.env` and fill in:

| Variable | What to enter |
| --- | --- |
| `BASIC_AUTH_PASSWORD` | WebUI login password. The username defaults to `admin`. |
| `CREDENTIAL_ENCRYPTION_KEY` | Generate with `openssl rand -hex 32`, or use a random passphrase of at least 16 characters. |

Keep the encryption key for restarts, upgrades and backups. Losing or changing it makes saved credentials unreadable.

### 2. Start the service

```bash
docker compose up -d
```

Open [http://localhost:8080](http://localhost:8080) and sign in with `admin` and the password you set.

### 3. Create your first task

1. In **Credentials**, add a **Hindsight** connection with its URL and optional API key, then a source connection if required. Use **Test** to check them. Google People, Google Drive and OneDrive also require OAuth setup and **Connect**.
2. In **Tasks**, choose the source, content to sync, bank type and destination bank. Leave the strategy empty to use the server or bank default.
3. Choose a schedule in the application timezone. WebCAL, CalDAV, Email and Steam default to **Every hour**; a blank schedule runs manually. Save the task disabled if you want to preview first.
4. Use **Dry-run** to preview, then **Run now** to sync. Check **Runs** for results and enable the task for scheduled syncs.

## 📖 Usage

### Choose a destination

| Bank type | Good for | How to retrieve the content |
| --- | --- | --- |
| **Memory bank** (default) | Events, notes, messages and facts that change over time | Recall and Reflect |
| **Knowledge bank** | Manuals, project documentation, policies and media | Knowledge search, or Reflect from a linked memory bank |

Create the target bank in Hindsight first. Each task writes to one bank. Existing tasks keep their memory destination and document IDs. To try a different destination, create a separate task, run a dry-run and verify the results before retiring the original task.

[Knowledge banks](https://hindsight.ai/oss/developer/knowledge-banks) must be enabled on the server. They accept plain text, files and tags. Memory-specific metadata, observation scopes and inline attachments do not apply. A named knowledge ingestion strategy must be configured on the server. Enable video in the file policy only for a server with a compatible media embedder and decoder. Hindsight slim requires PyAV for video, audio and HEIC. Linking banks is managed in Hindsight. Recall alone does not return knowledge passages.

### Protect synced documents

Set a per-task **Deletion limit** to pause automatic cleanup when a complete scan would remove more than the chosen percentage of previously tracked documents. For example, a limit of 20 allows two deletions out of ten and blocks three. Zero disables this check, including for existing tasks. Review the source permissions and filters before raising a limit. An explicit **Delete documents** action is separate from this safeguard.

Task actions are available from the **Tasks** menu:

| Action | When to use it |
| --- | --- |
| **Run now** | Sync without waiting for the next scheduled run. |
| **Dry-run** | Preview changes without writing to Hindsight or changing sync progress. |
| **Full reconcile** | Scan the whole source and check for missing destination documents. Shared crawl tasks use their shared ledger. |
| **Full re-ingest** | Upload every matching item again, including unchanged content. |
| **Re-extract memories** | Ask Hindsight to process previously saved text again with its stored retain parameters. This requires stored text, can incur model costs and leaves the source cursor unchanged. Available for non-shared memory tasks. |
| **Cancel run** | Stop the current run. Changes already made in Hindsight are not rolled back. |
| **Delete documents** | Pause the task and remove its documents and related memories or passages from Hindsight. The source stays intact. Shared crawl documents remain while other tasks reference them. |
| **Disable** | Pause scheduled syncs while keeping the task's configuration and progress. |

## ⚙️ Configuration

Use `.env` for the bundled Compose deployment. Configure source credentials, tasks and global sync settings in the WebUI.

| Variable | Required | Default / purpose |
| --- | :---: | --- |
| `BASIC_AUTH_USERNAME` | ✅ | WebUI and API username. Compose default: `admin`. |
| `BASIC_AUTH_PASSWORD` | ✅ | WebUI and API password. |
| `CREDENTIAL_ENCRYPTION_KEY` | ✅ | Credential encryption key: 64 hex characters, base64-encoded 32 bytes, or a passphrase of at least 16 characters. |
| `PUBLIC_URL` | — | Empty by default; OAuth uses the current browser origin. Set to use a fixed external URL. |
| `LOG_LEVEL` | — | `info`. Also accepts `debug`, `warn` and `error`. |
| `TZ` | — | Unset. Optional container timezone override; also initializes the application timezone (UTC when unset). |
| `DISABLE_AUTH` | — | `false`. Set to `true` to allow access without signing in; DO THIS ONLY IF YOU HAVE EXTERNAL AUTHENTICATION SETUP LIKE CLOUDFLARE ACCESS. |

For these additional variables, edit the Compose service's `environment` section. Setting them only in `.env` does not override the bundled configuration.

| Variable | Default | Purpose |
| --- | --- | --- |
| `DB_TYPE` | `sqlite` | Database: `sqlite`, `postgres` or `mysql`. |
| `DB_DSN` | `/data/hindsight-ingestion.db` for SQLite | SQLite file path or database connection string. Required for PostgreSQL and MySQL. |
| `LISTEN_ADDR` | `:8080` | HTTP listen address. |

## 🛠️ Development

<details>
<summary>Build, run and check the project locally</summary>

Requires **Go 1.26.10+** (or **1.27.3+** on Go 1.27), a C compiler for SQLite, and **Bun 1.3+**. From the repository root, in Bash:

```bash
cd frontend
bun install --frozen-lockfile
bun run build
cd ../backend
export BASIC_AUTH_USERNAME=admin
export BASIC_AUTH_PASSWORD=dev
export CREDENTIAL_ENCRYPTION_KEY=$(openssl rand -hex 32)
export DB_DSN=./dev.db
go run ./cmd/server
```

Reuse the encryption key on subsequent starts. Run `bun run dev` in `frontend/` for the development UI; it proxies the API to port `8080`.

Before submitting a change, run `gofmt -l internal cmd`, `go build ./...`, `go vet ./...` and `go test ./...` from `backend/`, and `bun run build` from `frontend/`. Build the frontend first when producing a server that serves the WebUI.

After changing API routes or request/response types, regenerate the contract and frontend types:

```bash
cd backend
go generate ./internal/api
cd ../frontend
bun run generate:api
```

Backend tests detect a stale OpenAPI contract.

</details>

## 📜 License

[MIT](LICENSE).
