# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

**WatchCow** is a fnOS App Generator for Docker that monitors running Docker containers and automatically converts them into official fnOS applications using the `appcenter-cli install-local` command.

The system works by:
1. Monitoring Docker events (container start/stop/die/destroy)
2. Detecting containers with `watchcow.enable=true` label
3. Generating fnOS-compliant application package using Go templates
4. Installing/starting/stopping/uninstalling via `appcenter-cli`

## Build & Development Commands

```bash
# Build for current platform
go build -o watchcow ./cmd/watchcow

# Cross-compile for fnOS (Linux amd64)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o watchcow ./cmd/watchcow

# Run with debug logging
./watchcow --debug

# Build fpk package for fnOS distribution
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o fnos-app/app/watchcow ./cmd/watchcow
cd fnos-app && fnpack build
```

### Manual Testing

```bash
# Create a test container with watchcow labels
docker run -d \
  --name test-nginx \
  --label watchcow.enable=true \
  --label watchcow.display_name="Test Nginx" \
  --label watchcow.service_port=80 \
  -p 8080:80 \
  nginx:alpine

# Use debug-generator to test package generation without Docker events
go run ./cmd/debug-generator
```

## Architecture

### Core Components

**1. Docker Monitor (`internal/docker/monitor.go`)**
- Listens to Docker daemon events via Docker API
- Maintains operation queue for serializing appcenter-cli calls
- Tracks container states (installed/not installed)
- Event handling: start → install/start app, die → stop app (stop only marks the container exited; docker stop emits both), destroy → uninstall app
- `runReconciler` reads all Docker containers immediately and every 15s, independently of the event subscription. A failed scan logs the error, suspends removal inference and retries on the next tick. `queueReconcileOperation` skips work already queued or still in backoff
- A start event can use an exact or stable-name dashboard configuration. Matching by image and ports waits for a full scan. After an event subscription starts, wait for a scan started under that subscription before queuing label installs from events. A destroy operation only cleans up the destroyed container
- Docker API negotiation and event stream setup each have a 5s timeout. A connected event stream can stay idle indefinitely. Container inspects and live dashboard or redirect lookups have a 10s budget. A live lookup can send one extra read on a transient error or after 5s, canceling any outstanding read on success. See `internal/docker/requests.go`
- Retry backoff (`docker/retry.go`): failures are reported with `operationFailed(key, …)` (logs `error`, `failures`, `retry_in`) and cleared with `operationSucceeded` (logs "重试成功" after failures). Waits after consecutive failures: 15s, 1m, 5m, 30m, 2h, 6h, then 24h. Keys: `start:<container>`, `stop:<container>`, `uninstall:<app>`. Docker events and dashboard actions always run at once and reset the backoff (container start, saved config, dashboard delete); state is in memory only

**1b. Run Log (`internal/eventlog/`, `internal/server/logs.go`)**
- `Store` appends JSON lines to segment files `$TRIM_PKGVAR/logs/events-<first id>.jsonl`; nothing is kept in memory. A new segment starts each day and at 512 KB. Retention: segments older than 7 days are deleted, then the oldest while all exceed 4 MB (`prune`, run when a segment starts and at startup; queries also hide entries older than 7 days). The single-file log of earlier versions (`events.jsonl`, `.1`) is deleted on startup. Messages and attribute values are truncated (2 KB / 512 B) so lines stay small
- `Store.Query` reads all segments per request (≤4 MB, a few ms) and pages by entry ID (`Before`/`After`, newest first) so pages stay put while entries arrive. Only the rows of the page are decoded: category/level/search are pre-checked on the raw line (the encoder writes `id`, `time` first and field fragments like `"category":"docker"` can only come from the fields), so keep the `Entry` field order. With no directory (`NewStore("")`) lines are kept in memory, for tests
- Every entry is stored as is (no folding of repeats). Disk writes are kept rare at the source instead: the periodic check is silent while state agrees and failed operations back off up to 24h (see Docker Monitor)
- Log messages are written in Chinese (the users are Chinese); attribute keys stay English (`app`, `container`, `error`…) so `events.jsonl` stays stable and greppable. The log page shows Chinese labels from `attrLabels` in `server/logs.go`; add a label there when introducing a new key.
- All output goes through slog into the run log; do not print to stdout/stderr (appcenter-cli output is captured into errors or Debug entries). The console handler only writes when stdout is a terminal. `fnos-app/cmd/main` discards stdout and appends stderr to `$TRIM_PKGVAR/stderr.log` (crash reports, failures before the run log opens, forced kills), truncated at start when over 1 MB
- Paths follow the fnOS environment variables: config in `TRIM_PKGETC` (`dashboard.gob`), runtime state and logs in `TRIM_PKGVAR`, generated packages in `TRIM_PKGTMP` (`fpkgen.TempDir`). `TRIM_PKGVAR/watchcow.sock` is baked into every generated package's CGI script, so it must not move
- `Handler` is a slog tee installed in `cmd/watchcow/main.go`: every slog record becomes an entry. Add `eventlog.CategoryKey, eventlog.CategoryDocker|CategoryWeb` attributes to file a record under a category; the default is `app`
- Docker events: `Monitor.eventLogger` (`docker/eventlog.go`) logs every container event (except `exec_*`); only start/stop/die/destroy are passed on to `handleDockerEvent`. A non-zero exit within 2 min of a `kill` event (docker stop/kill/restart) is logged as INFO, otherwise as WARN
- Web operations: `DashboardHandler.logRequests` middleware logs through the logger given with `server.WithEventLog` (so they also reach stdout); polling endpoints (`/containers`, `/logs/entries`) are skipped, handlers add details with `noteRequest`
- UI: `/logs` page + `/logs/entries` HTMX partial (polling, not SSE, because the app is served through fnOS CGI which may buffer streams). Pages of 100 entries; the hidden `before`/`after` form fields hold the cursor. Only the newest page polls; it pauses while the tab is hidden or text in the list is selected. Changing a filter returns to the newest page, and a page without newer entries (`data-newest`) clears the cursor so polling resumes. Sidebar lives in `web/templates/layout.tmpl`; links must stay relative

**Frontend assets (`web/css/bulma.min.css`, `web/js/htmx.min.js`)**
- Embedded verbatim from the official builds: Bulma 1.0.4 and htmx 2.0.11 (checked 2026-12: both are the npm `latest` tags; htmx 4.x is only the `next` tag and has breaking changes, so stay on 2.x)

**2. FPK Generator (`internal/fpkgen/`)**
- `generator.go` - Main generator, extracts config from container inspection, coordinates template rendering
- `template.go` - Template engine using embedded Go templates, converts AppConfig to TemplateData
- `types.go` - Core types: AppConfig, Entry, EntryControl, VolumeMapping
- `icons.go` - Downloads icons from URL or reads from `file://` local path
- `installer.go` - Wraps appcenter-cli commands (install-local, start, stop, uninstall)
- `templates/*.tmpl` - Embedded Go templates for manifest, cmd scripts, config files

**3. Templates (`internal/fpkgen/templates/`)**
- `manifest.tmpl` - fnOS app manifest
- `cmd_main.tmpl` - Main lifecycle script (start/stop/status)
- `cmd_empty.tmpl` - Empty scripts for install/uninstall callbacks
- `config_privilege.json.tmpl` - Run-as user configuration
- `config_resource.json.tmpl` - Docker project configuration

### Generated App Structure

```
<temp-dir>/
├── manifest                    # App metadata (name, version, description)
├── app/ui/
│   ├── config                 # UI entry JSON (supports multiple entries)
│   └── images/                # Entry icons
├── cmd/
│   ├── main                   # Lifecycle script (start/stop/status)
│   └── *_init, *_callback     # Empty hook scripts
├── config/
│   ├── privilege              # Run-as configuration
│   └── resource               # Docker project config
└── LICENSE
```

### Key Data Flow

```
Docker Event (container start)
        ↓
Monitor.handleDockerEvent() → shouldInstall() check
        ↓
Generator.GenerateFromContainer() → extractConfig() → parseEntries()
        ↓
NewTemplateData() → generateFromTemplates() + handleIcons()
        ↓
queueOperation("install") → Installer.InstallLocal()
        ↓
App appears in fnOS App Center
```

### Container Lifecycle Mapping

| Docker Event | fnOS Action |
|--------------|-------------|
| start (not installed) | Generate package + `appcenter-cli install-local` |
| start (already installed) | `appcenter-cli start` |
| stop/die | `appcenter-cli stop` |
| destroy | `appcenter-cli uninstall` |

## WatchCow Labels (v0.2)

### App-Level Labels
| Label | Default | Description |
|-------|---------|-------------|
| `watchcow.enable` | - | Required: set to `"true"` to enable |
| `watchcow.appname` | `watchcow.<container>` | Unique app identifier; 3-32 ASCII characters using letters, numbers, `.`, `_`, and `-` |
| `watchcow.display_name` | Container name | Human-readable name |
| `watchcow.desc` | Image name | App description |
| `watchcow.version` | `1.0.0` | App version |
| `watchcow.maintainer` | `WatchCow` | Maintainer name |
| `watchcow.install_volume` | System default volume or `1` | fnOS install volume index; overrides `appcenter-cli default-volume` |

### Entry Labels (default entry)
| Label | Default | Description |
|-------|---------|-------------|
| `watchcow.service_port` | First exposed port | Web UI port |
| `watchcow.protocol` | `http` | `http` or `https` |
| `watchcow.path` | `/` | URL path |
| `watchcow.ui_type` | `url` | `url` (new tab) or `iframe` (desktop window) |
| `watchcow.all_users` | `true` | Access permission |
| `watchcow.icon` | Auto-guessed | Icon URL or `file://` path |
| `watchcow.file_types` | - | Comma-separated file types for right-click menu |
| `watchcow.no_display` | `false` | Hide from desktop |

### Multi-Entry Support
Named entries use `watchcow.<entry>.<field>` format (e.g., `watchcow.admin.service_port`).
Entry fields: `service_port`, `protocol`, `path`, `ui_type`, `all_users`, `icon`, `title`, `file_types`, `no_display`, `control.*`

## Development Guidelines

### When Adding Features
- Container config extraction: `generator.go:extractConfig()` and `parseEntries()`
- Template data conversion: `template.go:NewTemplateData()`
- New config fields: Add to `types.go:AppConfig/Entry`, then update `extractConfig()` and `NewTemplateData()`
- New templates: Add `.tmpl` file to `templates/`, update `generateFromTemplates()` mappings

### Icon Handling
- Icons are downloaded via HTTP or read from `file://` paths
- Auto-guessing uses Dashboard Icons CDN based on image name mapping in `guessIcon()`
- Icons are resized to 256x256 PNG

### Debugging
- `--debug` flag enables slog.LevelDebug
- `cmd/debug-generator` - Test package generation with mock AppConfig
- Generated packages are in temp directories (cleaned up after install)
