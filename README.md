<p align="center">
  <img src="assets/trove-logo.svg" alt="Trove" width="200">
</p>

<p align="center">
  <b>A knowledge base AI agents read, but only humans can change.</b><br>
  Multi-infra agent knowledge base: markdown in git, proposals in, approvals bound to a digest.
</p>

<p align="center">
  <a href="README.hu.md">Magyar</a> ·
  <a href="DESIGN.md">Design</a> ·
  <a href="SECURITY.md">Security</a> ·
  <a href="AGENT-INSTRUCTIONS.md">Agent instructions</a>
</p>

> [!WARNING]
> **Alpha software. Do not use it in production or for confidential data.**
> Findings from two internal adversarial reviews (approval path, input handling) have been fixed, but there has been **no independent expert security review** yet. Do not point agents at a Trove you rely on, and do not expose it to a public network. See [SECURITY.md](SECURITY.md).

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/trove-hero.gif">
    <source media="(prefers-color-scheme: light)" srcset="assets/trove-hero-light.gif">
    <img src="assets/trove-hero.gif" width="1000" alt="An agent submits a diff as a proposal; the server checks path, content, secrets and frontmatter; the owner approves with the matching digest; the commit lands in kb.git while the audit log grows a hash chain.">
  </picture>
</p>

## The problem

- Agents work better with shared, written knowledge (runbooks, decisions, infra notes).
- Letting agents **write** that knowledge directly is risky: a wrong fact, a leaked secret or a prompt injection lands where every later agent reads it.
- Pull requests are a heavy workflow for a personal or small-team knowledge base, and an MCP client's "confirm" prompt is not a security boundary.

Trove keeps reading free and turns every change into a frozen proposal that a human approves on their own terminal (or in the built-in web UI).

## How it works

```mermaid
flowchart LR
  A["Agent<br>trove begin / submit"] -->|"frozen proposal<br>id + SHA-256 digest"| V{"Server validation<br>path, content,<br>secrets, frontmatter"}
  V -->|blocked| X["rejected at submit"]
  V -->|pending| R["Owner<br>trove review"]
  R -->|"trove approve id --digest"| C["Commit in kb.git<br>Trove-* trailers"]
  C --> L[("audit.jsonl<br>hash chain")]
```

1. **Propose.** `trove submit` freezes the proposal: an `id` and a SHA-256 `digest` over base, agent, topic, `supersedes` and the sorted changes. It cannot be edited afterwards.
2. **Validate.** On submit the server blocks bad paths, invalid content, secrets and missing frontmatter, and attaches warnings. Over MCP each write is checked too: a secret is refused before anything is stored, missing frontmatter is saved and listed in the answer.
3. **Approve.** `trove review` shows the full diff, never truncated (long reviews: pipe through a pager, `trove review <id> | less -R`). `trove approve <id> --digest <hash>` only applies if the digest matches what was reviewed.
4. **Commit.** Under one mutex: digest recomputed from stored content, staleness and validation rechecked on base and current HEAD, commit built with a temporary index, `diff-tree` must equal the proposed paths, audit line written, then `update-ref` compare-and-swap. If anything fails, nothing is applied.

Also:

- **File-level staleness.** `ready` / `stale` is computed on every read against the fresh HEAD (a touched file, its parent or child path, or a case twin changed). Submit refuses a stale draft (409 with the files and the next step) and keeps it; a pending proposal can still become stale later. Stale proposals and drafts with an old base are rebased with `trove rebase <id>`: the old one becomes `superseded` and a new draft opens at HEAD, with its own check, digest and review. Files nothing touched since the old base are carried over. A stale file is not carried over (that would revert an approved change); the answer gives why, the diff of what changed in the knowledge base, the agent's own change and its old version, and the file is kept in the new draft as `unresolved`. Check and submit are refused until each one is rewritten, edited or deleted, or dropped with `trove drop <path>` (the knowledge base file stays; a local change of it is undone and kept in `.trove/dropped/<id>/`). If the knowledge base already holds the proposed content, the file needs nothing. Repeating the rebase of a superseded proposal returns the same new draft. There is no line-level merge. The CLI copies the old content to `.trove/rebase/<id>/` first; an interrupted rebase is recorded in `.trove/state.json` and `sync`, `begin`, `submit`, `drop` refuse until `trove rebase <id>` is run again. Files edited in between are never overwritten.
- **No queue.** Pending proposals are an unordered set; any `ready` one can be approved in any order. Overlaps are flagged, not blocked.
- **Hash-chained audit.** `<data>/audit.jsonl`, canonical JSON lines, checked by `trove audit verify`.
- **Small.** One Go binary (server, client, MCP gateway), standard library only, shells out to `git`.

## Quick start

`trove init` creates a complete first setup: config, data folder, an owner (approver) token and agent tokens. The main path is Docker:

```sh
docker build -t trove:local .                       # 1. build the image
mkdir trove                                         # 2. setup folder, owned by you
docker run --rm -it --user "$(id -u):$(id -g)" -v "$PWD/trove:/data" \
  trove:local init --host-dir "$PWD/trove"          # 3. wizard (Enter keeps the safe defaults)
docker run -d --name trove --read-only --cap-drop ALL \
  --security-opt no-new-privileges:true --user "$(id -u):$(id -g)" \
  -p 127.0.0.1:8470:8470 \
  -v "$PWD/trove/config:/config:ro" -v "$PWD/trove/data:/data" \
  trove:local serve --listen 0.0.0.0:8470           # 4. run the server
```

- At the end `init` checks the generated config with the same code `trove serve` uses and prints the next steps for your paths: the serve and Docker commands, the owner and agent environments (separately), MCP client config for Claude Code and Cursor, and the import command.
- `--user`: the files belong to you with mode 0600, so the container runs with your uid (still not root). On Docker Desktop (Windows, macOS) it can be left out; in PowerShell use `-v "${PWD}\trove:/data"`.
- `serve --listen 0.0.0.0:8470` applies inside the container only; `-p 127.0.0.1:...` keeps the port on the host's loopback.
- Without a terminal (CI, scripts, `docker run` without `-it`) `init` asks nothing and needs `--yes`:

```sh
trove init --yes --dir trove --agent laptop --agent ci --reader docs --allowed-dirs runbooks,decisions
```

What `init` creates (folders 0700, files 0600; Windows does not enforce these modes):

| Path | Content | Goes to |
|---|---|---|
| `trove/config/trove.json` | server config (`data_dir` `../data`, `tokens_file` `tokens.json`) | the server, read-only (`/config`) |
| `trove/config/tokens.json` | SHA-256 hashes only | the server, read-only |
| `trove/data/` | empty data directory | the server (`/data`) |
| `trove/owner/<name>.token` | approver token | the owner only, never an agent environment |
| `trove/agents/<name>.token`, `trove/readers/<name>.token` | agent and reader tokens | one file per agent |

Safe defaults and behavior:

- `listen` is `127.0.0.1:8470`. A non-loopback address (`0.0.0.0`, a LAN or VPN address) prints a warning (Trove has no TLS of its own) and needs a confirmation, or `--allow-non-loopback` with `--yes`.
- `validation.allowed_dirs` is `infra`, `projects`, `apps`, `claude`, `snippets`, `runbooks`, `decisions` unless you choose others (`--allowed-dirs`). An empty list is refused; it never means "everything".
- An existing setup is never overwritten without `--force`; `--force` replaces every token but keeps the knowledge base.
- Tokens are 256-bit random values. They are written only to the token files (atomically: temp file, then rename), never printed or logged; `--show-tokens` prints them once. An interrupted or failed run removes what it wrote.
- An agent running as your user can read `owner/` too: move the owner token into a password manager or a folder the agent cannot read.

The knowledge base starts with a short welcome note (`INDEX.md`), so agents can sync right away. `init` writes it as the first commit directly into the data folder (owner side, no token involved), marked with a `Trove-Bootstrap: welcome` trailer and recorded in the audit chain; it is only written into an empty knowledge base and never touches an existing one (not even with `--force`). To import an existing knowledge base instead, create the setup with `--no-welcome`: import only accepts an empty server and does not replace the welcome commit.

Native binary instead of Docker (requires Go 1.22+ and `git`):

```sh
go build -o trove ./cmd/trove                 # Windows: -o trove.exe
trove init                                    # creates ./trove
trove serve --config trove/config/trove.json
```

Manual setup without `init`: `trove token new <name> <role>` prints a token and its `{"name","role","sha256"}` line for `tokens.json` (see [`tokens.example.json`](tokens.example.json)); copy [`trove.example.json`](trove.example.json) to `trove.json` and set `data_dir`, `listen` and `validation.allowed_dirs`.

Agent side (agent token):

```sh
export TROVE_URL=http://127.0.0.1:8470        # or the https:// URL of your proxy
export TROVE_TOKEN_FILE="$PWD/trove/agents/agent.token"
mkdir -p ~/kb-mirror
trove sync --dir ~/kb-mirror
trove begin "backup retention" --scope runbooks
# edit files in the mirror
trove submit --dry-run   # asks the server: files, errors, warnings, diff; changes nothing
trove submit
```

Owner side (approver token, own terminal only):

```sh
export TROVE_URL=http://127.0.0.1:8470
export TROVE_APPROVER_TOKEN_FILE="$PWD/trove/owner/owner.token"
trove review                          # pending proposals
trove review <id>                     # full diff, warnings, digest
trove approve <id> --digest <digest>
trove reject <id> "reason"
```

Importing an existing KB (approver token, only into an empty server, so the setup needs `trove init --no-welcome`; any secret finding stops the import):

```sh
trove import /path/to/kb --history    # with git history (bundle), history is scanned too
trove import /path/to/kb              # files only, one commit
```

`--allow-secret-history` turns findings that exist **only** in older history into warnings. A finding in HEAD always blocks.

## Roles

One role per token. The server stores only the SHA-256 hash of each token.

| Role | Can | Cannot | Where it lives |
|---|---|---|---|
| `reader` | `sync`, `status`, search, read | open or submit proposals | background assistants, read-only tools |
| `agent` | read, plus own drafts: `begin`, `submit`, `rebase`, `drop`, `abort`, `list` (own; `--all-agents` adds other agents' submitted proposals), `show <id>` (read-only) | approve, reject, import, change other agents' proposals, see their drafts | the agent's environment |
| `approver` | `review`, `approve`, `reject`, `import`, `audit verify --remote` | treat it as full write access | the owner's machine only, never an agent environment |

Client token variables are separate on purpose:

| Variable | Token | Used by |
|---|---|---|
| `TROVE_TOKEN` / `TROVE_TOKEN_FILE` | agent or reader | `sync`, `status`, `begin`, `submit`, `list`, `show`, `rebase`, `drop`, `abort`, `instructions`, `mcp` |
| `TROVE_APPROVER_TOKEN` / `TROVE_APPROVER_TOKEN_FILE` | approver | only `review`, `approve`, `reject`, `import`, `audit verify --remote` |

## Security model

Full threat model: [SECURITY.md](SECURITY.md).

**What protects what**

| Threat | Defense |
|---|---|
| Approving more than you saw | Review is never truncated; approval requires the reviewed digest; digest recomputed from stored content; `diff-tree` must equal the proposed paths |
| Race between check and apply | The whole approve runs under one mutex; the branch moves with `update-ref <new> <old>` compare-and-swap |
| Prompt injection, invisible Unicode | Control, Unicode tag (U+E0000-E007F) and bidi characters blocked in content; other invisible characters warned; client output escaped |
| Path tricks | `.md` only, character allowlist; no `..`, hidden segments, `~`, `\`, `:`, Windows device names, NFD or non-Latin scripts; case-insensitive collision checks; allowed folders only |
| Secrets in the KB | Regex secret filter on content, topic, scope, path and import (private keys, `name=value`, known token formats, one level of base64) |
| Token leakage | Hash-only storage, constant-time compare; tokens from env or file, never a flag; approver commands never read `TROVE_TOKEN` and take the URL only from `--url` / `TROVE_URL`; no token over plain `http://` to a non-loopback host without `--insecure-http` |
| Queue and disk flooding | Per-agent and total open limits, 7-day expiry, daily byte and begin quotas computed from stored metadata |
| Tampered audit log | Hash chain detects edited, removed or reordered lines; `--expect-last` detects truncation |

**What it does NOT protect against**

- Anyone who can write the data directory can bypass everything (repo, proposals, audit log).
- The audit log is tamper-evident, not immutable: a writer can recompute the whole chain. Save the last hash elsewhere.
- The secret filter catches accidental leaks, not deliberate evasion (splitting, custom encoding).
- Routine rubber-stamp approvals and false facts. The owner is the last filter.
- No HTTP rate limiting or connection limits, no full Unicode normalization, no warning for IPv6 addresses.
- A leaked agent token can fill the open queue until it is revoked. A leaked approver token is full write access.

**Operating rules**

- Never put the approver token in a shell profile or a shared `.env`. Provide it only for the approval, in a terminal that no agent runs in.
- Rejected requests are logged to `security.jsonl` (rotated, rate limited, not hash-chained), not to the audit log.
- The client does not follow redirects. If a reverse proxy sits in front, use the final `https://` URL.
- Check a knowledge base before importing it: `docker run --rm -v "<repo>:/src" -v "<kb>:/kb:ro" -e TROVE_KB_DIR=/kb -w /src golang:1.22 go test ./internal/validate -run KB -v`. Import blocks secrets, control characters, binary files, colliding paths and oversized files or history blobs.
- Report vulnerabilities privately through GitHub's "Report a vulnerability" (private vulnerability reporting) on the repository.

## Web UI

`trove serve` serves the embedded browser UI at **`/ui/`**. It is plain HTML, CSS and JavaScript with no CDN or third-party script. By default the owner can sign in over plain HTTP from any address, like most self-hosted apps, or over HTTPS. Set `web_require_https` to allow HTTPS only.

> **Use HTTPS-only for anything reachable beyond a trusted network.** Over plain HTTP the password and the session cookies travel unencrypted. Plain HTTP is only reasonable on a fully trusted LAN or inside a VPN (WireGuard, Tailscale/Headscale). Otherwise set `web_require_https` (`TROVE_WEB_REQUIRE_HTTPS=1`) and serve Trove through TLS.

- **First setup:** enter an existing owner (approver) token once, then enter a new password twice. The password must contain 15 to 128 characters. Setup is available only until the owner account is created; the token cannot reset an existing account.
- **Sign in:** use the owner password on a laptop, phone or other browser. The server uses Argon2id (19 MiB, 2 iterations, parallelism 1, random salt). Passwords and raw session credentials are never logged.
- **Session:** opaque access and refresh tokens are held in `HttpOnly; SameSite=Strict; Path=/` cookies. HTTPS uses `Secure` and `__Host-` cookie names. Plain HTTP uses separate non-Secure `trove-http-*` cookie names because browsers reject `Secure` cookies on HTTP; an HTTP session never authenticates an HTTPS request or the other way round. JavaScript never receives session tokens and uses no localStorage or sessionStorage. Access lasts 10 minutes; refresh has a fixed 7-day limit and rotates on every refresh. Reuse of a consumed refresh token revokes its session family. A bounded 5-second exact-pair retry window handles concurrent browser requests without extending the session.
- **Account:** change the password or sign out all devices from the Account page. Password changes revoke all sessions. The UI signs out the current session after 30 minutes without activity. At most 16 device sessions are retained.
- **Settings:** the owner can edit the allowed folders, the allowed extensions, the max files per proposal, whether proposals need approval and the default diff view of the review page (unified or split) on the Settings page. Approval is required by default; when it is turned off, a proposal that passes every validation check (paths, extensions, size, frontmatter, secret scan) is applied on submit through the same commit path as a manual approval, by the internal `auto-approve` actor (audited, `Trove-Approver: auto-approve` trailer), and one that cannot be applied (for example because another approval came in at the same moment) stays pending for the owner. The values are saved to `<data_dir>/settings.json`, which overrides the same keys of `trove.json` (the hand-written config is never rewritten and may be read-only). They apply at once without a restart and each change is written to the audit log (`settings`). Before saving, a dry run (`PUT /v1/settings?dry_run=1`) warns about conflicts: folders or extensions that still have files in the knowledge base, and open proposals that could no longer be approved. A damaged `settings.json` stops startup (fail closed). Like approve and reject, saving needs the owner browser session once a password is set. The same page can rename a top-level folder (`POST /v1/folders/rename`, `?dry_run=1` first): all files move in one commit made by the owner, the allowed folder list follows, an existing target folder is never merged into, and links inside notes are not rewritten (the dry run lists the files that mention the old path).
- **Home page:** number of files, words, characters and changes, a one-year activity chart (changes per day) and a few facts such as the longest file, the busiest day and the most active agent.
- **Read and approve:** folder tree, rendered markdown/source, file name and content search, wikilinks, full proposal diffs, warnings, digest, Approve and Reject. Approval still sends the exact reviewed digest and refuses changed or stale proposals.
- **API compatibility:** agent and reader bearer tokens continue to work. After owner password setup, raw approver bearer tokens can no longer approve or reject: use the owner browser session. They remain available for the other existing owner CLI operations. Keep those administrative tokens away from agents.
- **Browser trust:** a password session does not prove that a human clicked Approve. An agent or malicious extension controlling an authenticated browser can act through it even though HttpOnly prevents token extraction. Use an owner browser/profile that agents cannot control. See [SECURITY.md](SECURITY.md).
- Turn the static UI off with `"disable_ui": true`. This does not remove stored browser credentials or sessions.

For HTTPS, use direct Trove TLS (`tls_cert` and `tls_key`), or terminate TLS at a reverse proxy. For a proxy, set `web_trusted_proxies` to its exact source IP CIDR and have the proxy overwrite `X-Forwarded-Proto` with `https`. Preserve the external Host, or set `web_origin` to the exact external origin. The server never trusts arbitrary forwarded headers.

Plain HTTP needs no browser settings: the expected Origin is `http://` plus the Host the browser used. The source address does not matter, so it also works behind Docker NAT or a VPN that rewrites peer addresses. Setting `web_origin` (for example `http://192.168.1.20:8470`) pins the accepted Origin to one address and stops other host names that resolve to the server (DNS rebinding) from being used for sign-in attempts. A request that claims `X-Forwarded-Proto: https` from a peer outside `web_trusted_proxies` is refused, not downgraded. With `web_require_https` on, every plain HTTP sign-in is refused and `web_origin` must be `https://`.

The transport settings can be switched from the environment instead of `trove.json`, identically in Docker and native runs: `TROVE_WEB_REQUIRE_HTTPS` (`1`/`0`), `TROVE_WEB_ORIGIN`, `TROVE_WEB_TRUSTED_PROXIES` (comma-separated CIDRs). They override the file; empty means "use the file". See [`server.env.example`](server.env.example): copy it to `.env` for Docker Compose, or to `/etc/trove/trove.env` for the systemd unit in [`deploy/trove.service`](deploy/trove.service).

`GET /auth/state` reports whether setup is needed, whether HTTPS is required, and whether the current request may sign in over plain HTTP. `POST /auth/setup`, `/auth/login`, `/auth/refresh`, `/auth/logout`, `/auth/logout-all`, `/auth/password` and `GET /auth/session` implement the browser session. Cookie-authenticated mutations require the exact configured Origin and a session-bound CSRF cookie/header; no CORS is enabled. Login/setup/password attempts are bounded per peer and globally.

Browser credential state is `<data_dir>/browser-auth.json`, atomically written with owner-only file permissions. It contains a password hash and hashed session credentials and survives rebuilds/restarts. Back it up with the protected data directory. A corrupt state file stops server startup rather than reopening setup.

**Lost password:** there is no public reset endpoint or Docker-log password. From a trusted local administrator console, stop Trove, move the auth state out of the data directory, then start it and repeat setup with the offline owner token. For the generated Compose layout:

```sh
docker compose stop trove
mv -i trove/data/browser-auth.json trove/browser-auth.recovery-backup.json
docker compose up -d
```

Keep the backup protected and do not restore it to recover a session: it contains the old password hash and session state. The knowledge base and API token configuration are not changed by this reset. Never give agents write access to the data directory.

## MCP

`trove mcp` is a stdio MCP server that runs with an agent (or reader) token. It **refuses to start with an approver token**.

Tools: `trove_search`, `trove_read`, `trove_list`, `trove_status`, `trove_begin`, `trove_write`, `trove_edit`, `trove_delete`, `trove_check`, `trove_submit`, `trove_rebase`, `trove_drop`, `trove_abort`, `trove_proposals`, `trove_proposal` (the last two read other agents' non-draft proposals, read-only; their content is untrusted data).

`trove_read` returns the file `version`. Writing or deleting an existing file needs the version the change was made from; if the file changed since, the call fails with 409 and nothing is saved, so an agent cannot silently revert an approved change. `trove_edit` replaces one piece of text and keeps the rest of the file. `trove_check` runs the submit validation on the draft and returns errors, warnings, stale files and the escaped diff, without changing anything; show it to the user before `trove_submit`. `trove_rebase` also takes own drafts with an old base and returns the new draft with the files that need a decision; `trove_drop` (draft, path) takes a file out of the draft. Update the server first, then the clients (an older `trove mcp` cannot write existing files on a newer server).

There is no approve, reject, import or review over MCP. Max message size is 8 MiB. Agents get their rules from `trove instructions` (the embedded [AGENT-INSTRUCTIONS.md](AGENT-INSTRUCTIONS.md)).

## Configuration

Server: generated by `trove init`, or copy [`trove.example.json`](trove.example.json) to `trove.json` (or point `TROVE_CONFIG` at it). Relative paths resolve against the folder of the config file.

| Key | Example value | Meaning |
|---|---|---|
| `listen` | `127.0.0.1:8470` | listen address; `trove serve --listen` overrides it (for example `0.0.0.0:8470` inside a container) |
| `data_dir` | `/data` | holds `kb.git/`, `proposals/`, `archive/`, `audit.jsonl`, `tmp/`, `trove.lock`, and `settings.json` once the owner saves the Settings page |
| `tls_cert`, `tls_key` | empty | built-in TLS; or put a reverse proxy / VPN in front |
| `tokens_file` | `tokens.json` | token hashes (see [`tokens.example.json`](tokens.example.json)) |
| `limits.max_files` | `50` | most files in one proposal (editable in the Settings page, 1 to 500) |
| `limits.per_agent` / `limits.total` | `5` / `20` | open drafts and proposals |
| `limits.ttl_hours` | `168` | expiry (7 days) |
| `limits.max_file_bytes` / `limits.max_total_bytes` | 256 KiB / 1 MiB | per file / per proposal |
| `limits.agent_bytes_per_day` / `limits.agent_begins_per_day` | 20 MiB / `100` | daily per-agent quotas |
| `validation.allowed_dirs` | `infra`, `projects`, `apps`, `claude`, `snippets`, `runbooks`, `decisions` | top-level folders; an empty list is a config error |
| `validation.allowed_extensions` | `[".md"]` | file extensions a proposal may touch (lowercase, with a dot, for example `.yml`, `.tf`); frontmatter is required for `.md` only, every type is scanned for secrets, and non-markdown files also treat `key: value` like `key=value` |
| `validation.frontmatter_fields` | `title`, `updated`, `status` | required frontmatter (`INDEX.md`, `README.md` exempt) |
| `validation.extra_secret_patterns` | `[]` | your own secret regexes |
| `disable_ui` | `false` | `true` turns off the web UI under `/ui/` |
| `web_origin` | `https://trove.example.com` | exact browser origin; empty means scheme plus incoming Host; `http://` only when `web_require_https` is off |
| `web_trusted_proxies` | `["192.0.2.10/32"]` | exact trusted TLS proxy peer CIDRs; empty by default |
| `web_require_https` | `false` | `true` refuses browser sign-in over plain HTTP (recommended unless the network is fully trusted). The old `web_allow_tailnet_http` key is still accepted but ignored |

Client: environment variables (see [`.env.example`](.env.example)): `TROVE_URL`, `TROVE_DIR`, the token variables above, and `TROVE_INSECURE_HTTP=1` for a deliberate plain-http setup inside a VPN.

## Install

**Binary** (from source):

```sh
go build -o trove ./cmd/trove     # current platform
make build                        # dist/trove, static, trimmed
make cross                        # linux, darwin, windows (amd64, arm64) into dist/
```

**Docker**:

```sh
docker build -t trove:local .
cp docker-compose.example.yml docker-compose.yml   # expects a trove init folder at ./trove; do not edit it
cp server.env.example .env                         # all per-host values go here (uid/gid, bind address, HTTPS mode)
docker compose up -d
```

**Native service** (no Docker): [`deploy/trove.service`](deploy/trove.service) with the same variables in `/etc/trove/trove.env`.

The image runs as a non-root user on Alpine with `git`, works with a read-only root filesystem, exposes `8470`, reads `/config/trove.json` and keeps data in `/data`; `trove init` in the image writes its setup to `/data` (`TROVE_INIT_DIR`). A named volume is writable by the image user; a host folder on Linux needs `--user` (see Quick start). The example compose file binds to `127.0.0.1` only, drops all capabilities and sets memory and pid limits. Base images are pinned by tag only: for production builds pin them by digest (`FROM image:tag@sha256:...`) after checking the digest yourself.

## Limits and roadmap

First release limits: no TOTP second approval channel, no notifications, no HTTP rate limit, standard-library Unicode handling only, no editing in the web UI.

Planned (from the project plan, not built yet):

- [ ] Link-graph layer from `[[links]]` and frontmatter `related:` (markdown and git stay the source of truth)
- [ ] Line-level three-way merge of non-overlapping proposals (opt-in, flagged in review)
- [ ] Notification on submit (Telegram or similar) with an approve button
- [ ] TOTP-based approval through the agent, bound to the digest (second channel)
- [ ] Search index (SQLite FTS5 first)
- [x] Web UI, phases 1-2: read view and approval view (`/ui/`)
- [ ] Web UI, phase 3: editing (proposals from the browser)
- [ ] Multiple knowledge bases per server
- [ ] Stronger audit guarantees (separate logger, append-only attribute, remote collector)

## Contributing

Issues and pull requests are welcome. Please report vulnerabilities privately to the maintainers, not in a public issue (the contact will be defined before the public release).

```sh
gofmt -l .
go vet ./...
go test -race ./...
```

Without a local Go toolchain:

```sh
docker run --rm -v "$PWD:/src" -w /src golang:1.22 sh -c "gofmt -l . ; go vet ./... && go test -count=1 -race ./..."
```

The web UI's markdown renderer and link rules have their own tests (Node is used only to run them, never to build):

```sh
docker run --rm -v "$PWD:/src" -w /src node:20-alpine node --test internal/webui/jstest/
```

Tests create temporary git repositories, so `git` is required. The hero animation is a [HyperFrames](https://www.npmjs.com/package/hyperframes) composition in `assets/src/hero/` (re-render notes in its `<head>`).

## License

[MIT](LICENSE).
