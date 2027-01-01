# BDrive Agent Guidelines

This file contains instructions for agentic coding agents working on the BDrive codebase.

## 1. Build, Lint, and Test Commands

The project uses `task` (taskfile.yml) for build automation and standard Go toolchain.

### Build
- **Build Server:** `task server` (builds binary to `bin/teldrive`)
- **Build UI:** `task ui` (downloads frontend assets)
- **Full Build:** `task` (runs `ui` then `server`)
- **Install Dependencies:** `task deps` (runs `go mod download && go mod tidy`)
- **Generate Code:** `task gen` (runs `go generate ./...`)

### Test
- **Run All Tests:** `go test ./...`
- **Run Specific Package:** `go test ./internal/config/...`
- **Run Specific Test:** `go test -v ./internal/config -run TestConfigLoader`
- **Run with Race Detector:** `go test -race ./...`

### Lint
- **Run Linter:** `task lint` (runs `golangci-lint run`)
- **Format Code:** `go fmt ./...`

## 2. Code Style & Guidelines

### Formatting & Style
- **Go Standard:** Strictly follow `gofmt` and standard Go idioms.
- **Imports:** Group imports into standard library, 3rd party, and local packages.
- **Line Length:** Aim for readable line lengths (soft limit ~120 chars), but prioritize readability.

### Project Structure
- **`cmd/`**: Entry points for the application commands (server, check, etc.).
- **`internal/`**: Private application code.
  - **`config/`**: Configuration loading (Koanf based).
  - **`database/`**: Database interactions (GORM).
  - **`tgc/`**: Telegram client wrappers.
- **`pkg/`**: Library code that might be imported by other projects.
  - **`services/`**: Core business logic and API handlers.
  - **`models/`**: GORM database models.

### Naming Conventions
- **Interfaces:** Named with `-er` suffix (e.g., `Reader`, `Writer`) where appropriate.
- **Structs:** PascalCase.
- **Variables:** camelCase.
- **Constants:** PascalCase or SCREAMING_SNAKE_CASE.
- **Package Names:** Short, lowercase, single word (e.g., `config`, `auth`).

### Error Handling
- **Wrapping:** Use `%w` to wrap errors to preserve context.
- **Check Errors:** Never swallow errors. Handle them or return them.
- **Panic:** Avoid panic except during initialization/startup where recovery is impossible.
- **Logging:** Use `zap` logger via `logging.FromContext(ctx)`.
  - **Levels:** Use `Debug` for trace info, `Info` for general ops, `Error` for failures.
  - **Fields:** Use structured logging (e.g., `zap.String("key", "value")`).

### Configuration
- **Library:** Uses `knadh/koanf/v2`.
- **Loading:** Loads from Defaults -> Config File -> Env Vars -> Flags.
- **Validation:** Uses `go-playground/validator`. Ensure struct tags `validate:"..."` are present.
- **Mapping:** Use explicit mapping in `populate` method in `internal/config/config.go` (avoid reflection where possible).

### Database
- **Library:** GORM with PostgreSQL.
- **Migrations:** Use SQL migrations in `internal/database/migrations` or GORM auto-migration if configured.
- **Context:** Always pass `ctx` to database calls.

### Telegram Client (TGC)
- **Library:** `gotd/td`.
- **Session:** Managed via `internal/tgc` and database.
- **Concurrency:** Be mindful of Telegram rate limits. Use `tgc.NewMiddleware` with rate limiters.

### Frontend
- **Location:** `ui/` directory.
- **Assets:** Embeds frontend in binary via `embed` package or serves from `ui/dist`.

## 3. Development Workflow
1.  **Dependencies:** Ensure `task` is installed.
2.  **Generate:** Run `task gen` if modifying API definitions or generated code.
3.  **Test:** Write unit tests for new logic, especially in `internal/` packages.
4.  **Lint:** Run linter before committing.

## 4. Documentation Upkeep

### README, when tagging a release
Whenever a release is tagged, bring the "Improvements Over Upstream Teldrive" section of `README.md` up to date with what the tag ships (backend here, frontend in `bdrive-ui`), in a PR for review.
- Only list what is in a tagged release.
- Compare against Teldrive 1.8.3, the version forked from. Check upstream before saying what 2.x has.
- List a feature once, as added. Never list fixes to the fork's own features.
- List a fix only when the bug is in upstream's own code. If in doubt, leave it out or ask.
- Describe what a user gets. No config flags, endpoints or implementation history.
- When linking commits (here or in a changelog): for a frontend-only change, link only the `bdrive-ui` commit, never the backend bump commit used to get it built.

### CHANGELOG.md
- Add an entry under `Unreleased` as each user-visible change lands, whether it is backend or UI. At release time, rename that heading to the version and date.
- Groups: Added, Changed, Fixed, Upgrade notes. One plain line per entry. Unlike the README, fixes to the fork's own features belong here.
- Link commits as for the README: a frontend-only change links only the `bdrive-ui` commit.

### bdrive-docs, when tagging a release
Keep `bdrive-docs` in step with what is tagged: every tagged feature, with how to configure and use it, in a PR for review.
- Only document tagged work. The one thing that may run ahead is the API contract (`typespec/` and `openapi/`), which has to be merged first so nightlies build.
- Stick to BDrive itself. Third-party setup, such as reverse proxying the short-link listener, is out unless asked for.
- Assume technical readers: keys, defaults and behaviour, no hand-holding.
- bclone still calls its BDrive backend `teldrive`, and `README.md` and the docs say so. Remove those notes once bclone renames it.
- Take flags and defaults from the released binary (`teldrive run --help`) and use those spellings for config keys.
