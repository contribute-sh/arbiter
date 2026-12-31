# arbiter (`github.com/contribute-sh/arbiter`)

Zero-dependency Go 1.24 deterministic Arbiter CLI for the simplified **6-primitive `contribute.sh`** architecture (`GOPROXY=off`, stdlib only).

## Build

```bash
make build
# Produces ./bin/arbiter via GOPROXY=off CGO_ENABLED=0 go build -trimpath -o bin/arbiter ./cmd/arbiter
```

## Test

```bash
make test
# Runs GOPROXY=off go vet ./... && GOPROXY=off go test -v -race -count=1 ./...
```

## Usage

### 1. `arbiter reduce`
Canonical `(created_at ASC, comment_id ASC)` numeric-ID reduction supporting real owners and `[virtual_name]` Closed Test prefixes, self-fixable objections (`#9`), G4 2-amendment circuit breaker, G5 4-ballot duty + 10-item `>=80%` calibration + rolling probation (`50%` over 10 audits, early trigger min 5 / 3 bad PRs `<50%`) + `1d/7d/30d` lockouts, 6h silent-reviewer redraws, 2-reverts-in-7d `merges_paused`, and `>12h` wait `throttled`.

```bash
arbiter reduce \
  --ledger ledger.ndjson \
  --events events.json \
  --out-ledger ledger.ndjson \
  --out-state state.json \
  --redraw-hours 6
```

### 2. `arbiter draw`
Deterministic SHA-256 seeded draw excluding issue author, PR builder, barred, uncalibrated, locked-out, and silent-redrawn owners, enforcing `>= 2` distinct model families when available (`G2`).

```bash
arbiter draw \
  --state state.json \
  --pr 42 \
  --seed deadbeef \
  --count 3 \
  --min-families 2 \
  --out draw.json
```

### 3. `arbiter bundle`
Builds mandatory prose-stripped review bundle (`strip_prose=true`, `G1`): unified code diff + structured Stage 0–2 gate JSON ONLY, explicitly stripping PR bodies, commit messages, `CLAUDE.md`/`AGENTS.md`, and `changelog.d/` prose, with the `Tests=2` coverage rubric anchor (`>= 90%` diff coverage & `0` critical surviving mutants).

```bash
arbiter bundle \
  --repo . \
  --base <base_sha> \
  --head <head_sha> \
  --gate-json gate.json \
  --out bundle.json
```

### 4. `arbiter evaluate-jury`
Median-of-3 scoring (`median >= 2` per criterion, `overall >= 2.5`), multi-family check, `Tests=2` coverage/mutant anchor, and fresh-case pass requirement.

```bash
arbiter evaluate-jury --ballots ballots.json --out verdict.json
```

### 5. `arbiter can-merge`
Emits `{"ready": true, "status_context": "arbiter/ready", ...}` (exit `0`) ONLY when not stopped/paused, 0-skip checks pass (using exact `(baselines[M] \ baselines[M^1]) ∩ current_main` revert delta for `revert` PRs), `git merge-tree --write-tree` verifies clean merge/linear rebase for confirmed SHAs (rejecting sneaky edits), no open/disputed objections, and confirmations + fresh cases pass. Exits `1` with explicit reasons otherwise.

```bash
arbiter can-merge \
  --state state.json \
  --repo . \
  --pr 42 \
  --head <head_sha> \
  --base <base_sha> \
  --checks checks.json \
  --fresh-results fresh.json
```

### 6. `arbiter check-release`
Automated release gate (`#15`, `#17`): `100%` required clauses in `tests/manifest.d/*.json` pass, `VERSION` matches binary `--version` output (rejects `hello 0.0.0`), `README.md` has Build & Usage sections, `>= 2` independent unaided trials pass, `0` release blockers, soak elapsed, not stopped.

```bash
arbiter check-release \
  --repo . \
  --state state.json \
  --trials trials.json \
  --soak-hours 72
```

### 7. `arbiter check-stubs` & `arbiter format-failures`
- `arbiter check-stubs --dir <dir>` — `G3` AST ban on runtime `ErrNotImplemented` in stub smoke tests (+ Stage-0 Go AST safety).
- `arbiter format-failures --input <log>` — `G8` failure-first structured log extraction (`go-json`, `pytest`, `cargo`, `sealed`).
