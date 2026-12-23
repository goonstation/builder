# goonstation-builder

[goonhub](https://goonhub.com) sends build requests to this Go service. The builder checks out Goonstation, applies test merges, compiles the game with DreamMaker, builds browser assets and packages releases. goonhub manages build records, deployment to Overseer and notifications.

## Running

1. Copy [`.env.example`](.env.example) to `.env`.
2. Set `BUILDER_API_TOKEN` to the same value as goonhub's `GAME_BUILDER_TOKEN` (at least 32 characters). Generate a token with `openssl rand -hex 32`.
3. Set `BUILDER_GITHUB_TOKEN` to a read-only token for the game repository, private submodules and pull requests.
4. If goonhub runs on another host, set `BUILDER_BIND` to the builder's private VPN address. **Never expose the API publicly.** It has no TLS.

Start the service and check it with the default bind address and port.

```sh
docker compose up -d
curl http://127.0.0.1:8080/livez
```

Compose builds from this checkout by default. Run `docker compose up -d --build` after updating. For a published image, pin `BUILDER_IMAGE` to a release tag and run `docker compose pull && docker compose up -d`.

Keep the `builder-data` volume across updates. It stores Git mirrors, runtimes, server workspaces, RSC manifests, event logs and artifacts.

On SIGTERM or SIGINT the builder rejects new builds with HTTP 503 and lets running
and queued builds finish. It keeps serving downloads until event streams and
downloads have been idle for five seconds. An idle builder exits immediately.
When the drain timeout expires, the builder cancels unfinished builds and allows
up to 30 seconds for recording results and closing HTTP connections.

Set `BUILDER_STOP_GRACE_PERIOD` in `.env` to at least 40 seconds longer than
`BUILDER_DRAIN_TIMEOUT` (default Compose grace period `2m40s`). If you maintain
a separate Compose file, update its `stop_grace_period` too. Wait for builds to
finish before the first upgrade because the old container still cancels on stop.

## Configuration

Edit `.env` and run `docker compose up -d` to apply changes. See [config.go](internal/config/config.go) for all defaults, including download mirrors and Git settings.

| Setting | Default | Purpose |
| --- | --- | --- |
| `BUILDER_BIND` / `BUILDER_PORT` | `127.0.0.1` / `8080` | Compose host address and port |
| `BUILDER_LISTEN_ADDR` | `:8080` | HTTP listener inside the container |
| `BUILDER_DATA_DIR` | `/data` | Persistent workspace |
| `BUILDER_MAX_CONCURRENT` | `2` | Concurrent builds across servers. Each server runs one build at a time. |
| `BUILDER_KEEP_BUILDS` | `3` | Finished builds retained per server |
| `BUILDER_DRAIN_TIMEOUT` | `2m` | Maximum time for accepted builds and follow-up downloads to finish on shutdown |
| `BUILDER_COMPILE_TIMEOUT` | `300s` | DreamMaker timeout |
| `BUILDER_NODE_INSTALL_TIMEOUT` | `300s` | npm install timeout |
| `BUILDER_STEP_TIMEOUT` | `300s` | Other command timeouts |
| `BUILDER_ISOLATE` | `true` | Run build commands as a separate user |
| `BUILDER_BUILD_UID` / `BUILDER_BUILD_GID` | `1000` / `1000` | Build user and group, distinct from the service account |

## CDN uploads

For direct uploads, set `BUILDER_R2_ENDPOINT`, `BUILDER_R2_BUCKET`, `BUILDER_R2_ACCESS_KEY_ID` and `BUILDER_R2_SECRET_ACCESS_KEY` together. Scope credentials to that bucket with list, read, write and delete access. `BUILDER_R2_REGION` defaults to `auto` for R2.

Include `cdn.upload` in the [build spec](#build-spec) to use the bucket. Full builds upload missing hashed assets under `<serverId>/`. Full builds and map switches both publish RSC packages. Without `cdn.upload`, goonhub handles CDN deployment using the [artifacts](#artifacts).

### RSC publication

| Mode | Environment override | Object key |
| --- | --- | --- |
| Automatic rotation | None (default) | `rsc-shared/<serverId>/v<N>/rsc.zip` |
| Fixed URL | `BUILDER_RSC_AUTO_ROTATE=false` | `rsc-shared/<serverId>/rsc.zip` |
| Per build | `BUILDER_PER_SERVER_RSC=false` and leave rotation unset | `rsc/<serverId>/<buildId>.zip` |

In every mode, send the per-build key and URL. The builder selects the actual key before compilation and updates `PRELOAD_RSC_URL` to match. Changing the version directory triggers a fresh download in Dream Seeker 516.1688.

Both shared modes skip uploads when the object exists and resource paths, sizes and SHA-256 hashes match the last upload. The BYOND 516 parser ignores timestamps and record order. The builder still creates the local ZIP.

**Rotation starts at v1.** Each version's first upload sets its baseline. Later uploads overwrite that version. When new or modified resources reach either threshold, the **next build** publishes a new version. Each changed resource counts once at its full size. Removals trigger an upload but do not count toward rotation.

| Setting | Default | Purpose |
| --- | --- | --- |
| `BUILDER_RSC_ROTATE_BYTES` | `20971520` | Changed bytes (20 MiB) |
| `BUILDER_RSC_ROTATE_PERCENT` | `10` | Changed resources as a percentage of the baseline count |
| `BUILDER_RSC_MIN_VERSION` | `1` | Raise above the current version to force a refresh |

Keep bucket expiration scoped to `rsc/`. After a successful rotation, the builder keeps the latest three versions per server under `rsc-shared/`. Cleanup failures produce a warning and retry at the next rotation.

Manifests live in `/data/servers/<serverId>/rsc/`. If local state is lost, rotation resumes above the highest version in the bucket. If both are lost, raise the minimum above all previously used versions.

#### Background RSCs

To keep the preload RSC small, we have a list of large resources in the game repo's `tools/rsc_packs.txt`. Players download those in the background after connecting.

Each line is an RSC name and a path, such as `instruments sound/musical_instruments/`. A path ending in `/` includes the whole folder.

Background RSCs are stored under `rsc-shared/<serverId>/background/` and rotate independently. One that matches no files fails the build.

## API (v1)

Send `Authorization: Bearer <BUILDER_API_TOKEN>` with every `/v1` request. Only `GET /livez` is public. It returns `ok`.

| Method and path | Response |
| --- | --- |
| `GET /v1/health` | Service and API versions, upload availability (`cdnUpload`) and running builds |
| `POST /v1/builds` | `202 {id}` with a `Location` header |
| `GET /v1/builds/{id}` | Build ID, server, start time, running state and result when available |
| `GET /v1/builds/{id}/events?after=<seq>` | Resumable NDJSON stream |
| `DELETE /v1/builds/{id}` | `202` on cancellation, `409` if already finished |
| `GET /v1/builds/{id}/artifacts/{name}` | File with Range support, `409` unless the build succeeded |
| `GET /v1/runtimes/byond/{major}.{minor}.tar.gz` | BYOND install archive |
| `GET /v1/runtimes/rustg/{version}.zip` | rust-g archive |
| `GET /v1/runtimes/byond-tracy-writer/latest.zip` | Profiler archive |

Errors use `{"error":"..."}`. Build submissions return `409` for duplicate IDs or busy servers, `422` for invalid specs or unavailable uploads, and `503` during shutdown.

### Build spec

```json
{
  "buildId": 1234,
  "serverId": "main1",
  "mapSwitch": false,
  "repo": "goonstation/goonstation",
  "branch": "master",
  "byond": { "major": 516, "minor": 1667 },
  "rustgVersion": "3.4.0",
  "mapId": "COGMAP2",
  "rpMode": false,
  "cdn": {
    "version": 1,
    "baseUrl": "https://cdn.goonhub.com/main1",
    "preloadRscUrl": "https://cdn.goonhub.com/rsc/main1/1234.zip",
    "upload": { "assetsPrefix": "main1/", "rscKey": "rsc/main1/1234.zip" }
  },
  "timezone": "America/Toronto",
  "testMerges": [{ "prId": 123, "commit": "0123456789abcdef0123456789abcdef01234567" }],
  "config": { "secrets": "KEY value\nOTHER_KEY value" },
  "buildEnv": { "DISCORD_BOT_URL": "..." }
}
```

- `buildId` is goonhub's `GameBuild` ID and the game's `BUILDSTAMP`.
- Map switches require `mapId`, skip fetching and reuse the last full build's CDN manifest.
- `cdn.upload` requires `assetsPrefix` of `<serverId>/` and `rscKey` of `rsc/<serverId>/<buildId>.zip`.
- `timezone` defaults to `UTC`. Omit a test merge's `commit` to use the PR head.
- `config.secrets` goes into `config/config.txt` and `buildEnv` into `.env.build`. See [spec.go](internal/build/spec.go) for reserved keys and validation. Unknown fields are rejected.

### Events

The stream replays events after the supplied sequence number, then follows the build until `result`. Reconnect with `after` set to the last `seq` received. Each event has a timestamp (`ts`). Heartbeats arrive roughly every two idle seconds and have no `seq`.

| Type | Additional fields |
| --- | --- |
| `log` | `stream` (`out` or `err`), `line`, optional `group` |
| `commit` | `commit` before test merges |
| `testmerge` | `prId`, `commit`, `merged`, optional `conflicts` |
| `result` | `status` (`succeeded`, `failed` or `cancelled`), optional `error`, `branchCommit`, `author`, `message`, `artifacts` |

### Artifacts

Each result artifact includes `name`, `size` and `sha256`.

- `game.tar.gz` contains the game and runtime secrets for Overseer.
- `rsc.zip` contains `goonstation.rsc`.
- `cdn.tar.gz` contains browser assets for full builds with CDN output and no direct upload.

## Security

Keep Docker's default capabilities and leave `no-new-privileges` off. The builder needs file capabilities to run repository code as a separate user. Disabling isolation exposes service credentials to that code.

The service holds API, GitHub and storage credentials. It fetches GitHub sources into local mirrors, confines workspace access with `os.Root` and adds runtime secrets during packaging. Protect the data volume and API token because retained game archives contain secrets.

Test merges can read compiled sources including `+secret`, alter cached dependencies and affect concurrent builds sharing the build user. Set `BUILDER_MAX_CONCURRENT=1` to prevent overlap. Configure network isolation at deployment.

## Development

Use Go 1.27 for checks and the [Dockerfile](Dockerfile) for the full game toolchain.

```sh
go vet ./...
go test -race ./...
```

See [the object storage integration test](internal/objstore/integration_test.go) for running against a local S3-compatible server.
