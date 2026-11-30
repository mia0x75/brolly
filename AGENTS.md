# Repository rules

All code changes must pass the checks below before commit or delivery.

## 1. General rules

| Rule | Requirement |
| :--- | :--- |
| Keep it simple | Prefer direct, maintainable code with clear responsibilities and few dependencies. Add abstractions only when they solve an existing problem. |
| Check the source | Read the current source, configuration and schema before editing. Do not guess APIs or rely on remembered behavior. Read logs only when the sensitive-file rules below permit it. |
| Measure performance | Support hot-path and algorithm changes with benchmarks or metrics. Evaluate memory layout where relevant; use SIMD only under the conditions in section 3.3. |
| Pass both gates | Do not commit, propose a commit or claim completion while static checks or review have open issues. |
| Language | Follow the English-only writing rules below for every change. |

### Language and wording

- Code, comments, documentation, plans, change notes and commit messages must be in English. Chinese prose is not allowed in these files or commit messages. Chat may be in Chinese.
- Use plain, natural English. Name the behavior, cause or constraint directly. Avoid AI-style boilerplate, canned introductions, promotional claims, filler and generic statements about improving quality or robustness.
- Comments should explain a reason or constraint that the code does not make clear. Do not narrate the code.
- Keep non-English test data when it exercises Unicode, IDN or language-specific behavior. Do not translate or remove those inputs merely to make a text scan pass.
- Before every commit, inspect all added or changed prose and the commit message for language and wording. Treat violations as review findings and fix them before committing.

## 2. Checks and review

After changing or refactoring code, run these steps in order:

1. Run backend and frontend checks. Every command must exit 0 with no errors or warnings.
2. Load and run the `ponytail-review` skill. Resolve every finding.
3. Commit or deliver only after both steps pass.

If review leads to any code change, return to step 1 and repeat the full sequence.

### Step 1: Static checks and tests

#### Backend: Go 1.27+

Run backend commands from the repository root. Go 1.27+, a C compiler, `CGO_ENABLED=1`, and a compatible `golangci-lint` are required.

Check `go env GOWORK` before running checks. If an inherited parent workspace excludes this checkout, disable it for the validation shell; retain a workspace that intentionally includes the module:

```bash
# Only when the inherited workspace excludes this checkout:
export GOWORK=off
```

The full race suite includes container-based E2E tests. Before running it:

- Start a Docker daemon with Buildx, or configure an equivalent Podman setup supported by Testcontainers. Set `DOCKER_HOST` and socket settings when required by that runtime.
- Rebuild the application image from the current checkout using the image-build command in the Makefile's `e2e-test` target. The default test image is `brolly-e2e`; set `BROLLY_IMAGE` when using a different local tag. Do not validate changed source against an older image.
- Invoking `make e2e-test` performs that build and runs the standalone E2E suite. It does not replace the full race suite below. Record any additional runtime or image-build settings with the acceptance results.

Then run these commands in order, rebuilding the E2E image before the race suite if the source changes:

```bash
export CGO_ENABLED=1
go build ./...
go vet ./...
go test -race ./... -timeout=20m
golangci-lint run ./...
```

Every command must exit 0 without errors or warnings. Do not add `//nolint` comments without permission; fix the cause instead.

#### Frontend

Run frontend checks from `frontend/`, using the Bun version declared in `frontend/package.json`. From the repository root:

```bash
(
  set -e
  cd frontend
  bun install --frozen-lockfile
  bun run verify
  bun run build
)
```

The `verify` script runs type checks, lint, formatting checks, tests, unused-code checks and duplication checks. ESLint must report unused disable directives.

### Step 2: Code review

`ponytail-review` is an OpenCode skill, not a shell command. Load it with the skill tool, or invoke `/ponytail-review` to review the current diff. Never run it in bash.

Start review only after every step 1 check passes. The review must have no open logic, architecture, security, performance or naming findings. After any code fix, rerun all checks and review again.

## 3. Go architecture and performance

### 3.1 Dependencies

Use this dependency direction as guidance for new boundaries within the existing packages; it does not require introducing these directory names or reorganizing unrelated code:

```text
transport (HTTP/GraphQL/gRPC) -> service -> domain <- repository
```

- The domain layer may use the standard library only. Do not import `database/sql`, web frameworks, logging libraries or third-party helpers there.
- Define interfaces at the consumer, or in the domain layer. Implement them at the provider, such as a repository or agent. Keep interfaces small; prefer single-method `-er` interfaces.
- Assemble dependencies explicitly through the existing entry and construction paths: root `main.go` calls `cmd.Execute()`, and `server.NewServer` constructs the server and resolver dependencies. Follow these paths for local changes; do not introduce a `cmd/.../main.go` layout without a separate restructuring request. Do not keep runtime state in package globals. Do not perform I/O, network access or heavy computation in `init()`.

### 3.2 Names, generics and APIs

- Use `snake_case.go` filenames.
- Use short, lowercase package names. Avoid catch-all names such as `util`, `common`, `misc` and `base`; name the responsibility, such as `strutil`, `token` or `retry`.
- Avoid stuttering: use `ticket.Service` and `ticket.NewService`, rather than `ticket.TicketService`.
- Short-lived local variables may use short names such as `i`, `j`, `buf` and `ctx`. Use descriptive names for exported values and struct fields.
- Use generics for type-safe containers, slice/map transformations and repeated code with the same structure. Avoid nested constraints or generic business APIs when a simple interface or a single implementation suffices.
- For constructors with more than three optional parameters, use functional options (`WithXxx`) or an explicit `Config` struct.
- Prefer composition over deep struct embedding.
- Exported functions that perform I/O or cross a layer boundary must take `ctx context.Context` first.
- Wrap errors with context: `fmt.Errorf("fetch user %d: %w", id, err)`.
- Do not panic in business logic. Startup in `main` may fail fast when required configuration is missing.

### 3.3 Go 1.27+ hot paths

For data-heavy loops, parsing, hashing, metric aggregation and stream filtering:

1. Use memory layouts and loops that support vectorization.
   - Prefer a structure of arrays over an array of structures for batch calculations when it keeps values contiguous and avoids gathers.
   - Move slice length checks out of hot loops, for example `if len(a) < n || len(b) < n { return }`. For fixed windows, consider full slice expressions such as `s[i : i+8 : i+8]` to help bounds-check elimination.
   - Use SIMD only when benchmarks show a benefit. Go 1.27's `simd` and `simd/archsimd` packages require the experimental `GOEXPERIMENT=simd` setting; obtain explicit approval before enabling it. Verify support in the actual toolchain, isolate experimental code behind build constraints, and preserve ordinary builds without that experiment and a tested scalar fallback. Do not assume a fixed-step or branchless loop will be vectorized; measure it.
   - Handle alignment, the vector body and the scalar tail without out-of-bounds accesses.
   - Avoid data-dependent branches in measured hot loops where masks, selection or lookup tables provide a better result.
   - Hardware-specific AVX2, AVX-512, NEON or SVE code must have a scalar fallback selected through `golang.org/x/sys/cpu` or build tags. Test vector and scalar results for exact agreement.
2. Limit allocation and padding.
   - Order fields in frequently allocated structs from larger to smaller values, such as pointers/slices/int64, int32, int16 and bool, to reduce padding and GC work.
   - Preallocate hot-path slices with `make([]T, 0, cap)`. Reuse large buffers when appropriate. Clear retained references before returning buffers to a `sync.Pool`.

## 4. Frontend: React 19, TypeScript and Tailwind v4

### 4.1 Files and imports

- Use the `~/` or `@/` alias configured in `tsconfig.json` for imports from `src/`. Avoid deep relative paths such as `../../../`.
- Follow the repository's existing component filename style, such as Next.js `kebab-case.tsx` or Vite `PascalCase.tsx`.
- Export components as named `PascalCase` functions.
- Put custom hooks in `src/hooks/use-*.ts` and name the functions `useXxx`.
- Use `UPPER_SNAKE_CASE` for static constants and enum arrays.

### 4.2 TypeScript

- Enable `strict` and `noUncheckedIndexedAccess`.
- Do not use `any`, `as any`, non-null assertions or `@ts-ignore`. Use `unknown` with type guards or a `zod` schema when the type is uncertain.
- Use inline type imports: `import { type ComponentProps } from "react"`.
- Prefix unused parameters with an underscore: `(_unused) => {}`.

### 4.3 React and styling

- Declare components as named functions and destructure props in the signature: `export function MyComponent({ propA, propB }: MyComponentProps)`.
- Do not use `React.FC`. Use named exports unless a Next.js file convention requires a default export, as with `page.tsx`, `layout.tsx` and `icon.tsx`.
- Add `"use client"` only to leaf components that need hooks, event handlers or browser APIs.
- Do not call bare `fetch` inside components. Put requests in the shared API layer, such as `src/lib/api.ts` or `src/api/`, with `@tanstack/react-query` or `urql` for caching and state.
- Use Tailwind CSS v4 utility classes. Merge conditional classes with `cn()` from `~/lib/utils`; do not import `clsx` directly.
- Generate `components/ui/` shadcn components with the CLI (`bunx shadcn@latest add <name>`). Do not edit their internals without explicit permission.
- Never render unsanitized content with `dangerouslySetInnerHTML`.

## 5. Databases and sensitive data

### 5.1 SQLite

- SQLite is the only supported storage backend. There is no second storage implementation. MySQL, MariaDB, PostgreSQL, SfsDB and all other storage backends are unsupported.
- Do not add alternative storage drivers, backend selection settings or compatibility layers.
- Query logs and dashboard metrics use one embedded SQLite database through `github.com/mattn/go-sqlite3`. Keep database access in `storage/`; builds require CGO.
- Use `?` placeholders for query values. List selected columns explicitly and bound retention updates/deletes with a `WHERE` clause.
- WAL allows readers to continue during writes, but SQLite has one writer at a time. Keep write transactions short and avoid holding the writer semaphore during large reads.
- Commit each query-log batch and its metric deltas in the same transaction. Window coverage and counts must come from the same read snapshot.
- Use keyset/cursor pagination for query logs. Avoid deep `OFFSET` pagination and database queries inside per-entity loops.
- Schema versions and upgrades live in `storage/db.go`, using `PRAGMA user_version`. Preserve existing upgrade paths and test both fresh databases and upgrades when changing the schema.

### 5.2 Sensitive files and output

Do not proactively read:

- `.env`, `.env.*`, `*.key`, `*.pem`, `*.p12`, `*.jks`, `*.keystore`, `id_rsa`, `id_ed25519`, `*.token`, `*.session`, `*.log` or `*.dump`.
- Samples or data files containing real phone numbers, government IDs, email addresses or private network topology.

Do not print or hardcode real keys, API keys, JWTs, database connection strings, private IPs/ports or weak passwords in responses, comments or tests. If credentials are hardcoded, report only the path and line number and replace them with environment variables or injected configuration; do not reproduce the value.

Use placeholders such as `MOCK_PHONE`, `MOCK_ID`, `MOCK_EMAIL` and `MOCK_TOKEN` in tests. Do not expand sensitive regional or political enumeration lists; describe their structure when working on locale or region configuration.

## 6. Commits and delivery

### 6.1 Commit messages

Use Conventional Commits with a short English subject naming the actual change:

```text
<type>(<scope>): <concise English subject>

[optional body explaining why the change was made]
```

Types: `feat`, `fix`, `refactor`, `perf`, `test`, `docs`, `chore`.

Keep each commit focused on one change. Do not use vague messages such as `update`, or generic claims about improvements.

### 6.1.1 Upstream ports

Port the intent when upstream and local implementations differ; do not overwrite whole packages.

- Fetch the latest remote code before each port. Pull or rebase when needed and confirm the baseline before editing.
- Keep one local commit per upstream commit. Follow the established local port message format.
- Preserve the upstream hash in an `Upstream-Commit:` trailer and its author in a `Co-authored-by:` trailer. Use the current user as the local Git author.
- Remove upstream task, bug, issue, advisory and PR identifiers from code, comments, tests and commit messages, including issue-closing references. Describe the behavior; use only the upstream hash trailer for traceability.

### 6.2 Before delivery

- [ ] The change meets the request and dependency rules; no unapproved stack changes or dependencies.
- [ ] New comments are English and explain intent or boundary conditions.
- [ ] Hot paths account for allocation, field alignment and bounds checks where relevant; SIMD follows section 3.3 and has benchmark evidence. No `any` or unexplained magic values.
- [ ] Changed core logic and edge cases have passing tests, including vector/scalar agreement where relevant.
- [ ] No debug prints, unauthorized `//nolint` comments or sensitive output remain.
- [ ] Backend checks and frontend lint/typecheck/format/build pass without warnings.
- [ ] The latest `ponytail-review` passes with no open findings.

## 7. Check reference

| Step | Check | Pass condition | On failure |
| :--- | :--- | :--- | :--- |
| 1.1 Backend | Repository root: `go build ./...`, `go vet ./...`, `go test -race ./... -timeout=20m`, `golangci-lint run ./...`; workspace, CGO and current-source E2E image prepared as above. | Exit 0, no errors or warnings | Fix the cause; no suppression without permission. |
| 1.2 Frontend | In `frontend/`: `bun install --frozen-lockfile`, `bun run verify`, `bun run build`. | Exit 0, no errors or warnings | Fix the cause; do not bypass types with `any`. |
| 2 Review | Load the `ponytail-review` skill, not a shell command. | No open findings | After a code fix, repeat step 1 and review. |
| 3 Delivery | Summarize or commit the change. | Steps 1 and 2 have passed. | Finish the failed check first. |
