# Mixed-pool cooldown reset fork

This branch is based on CLIProxyAPI v8.1.22, commit `f54522960`.

1. `fix(claude): report the pool reset for mixed-provider cooldowns` is the
   upstream candidate. With passthrough headers enabled, a 429 for an exhausted
   pool gets `anthropic-ratelimit-unified-status` and
   `anthropic-ratelimit-unified-reset` headers from the same `Retry-After`
   snapshot. This includes pools that mix Claude with another provider (such as
   an Antigravity alias for `claude-opus-5-5`, including late-switched thinking
   variants like `-low` or `-medium` and Antigravity `QUOTA_EXHAUSTED` terminal
   stops). Raw unified headers from the last attempted credential are suppressed
   on exhausted, expired, and partial-pool 429s so a recovered or still-usable
   sibling never gets hidden behind another account's multi-hour reset.
2. The fork-only commit sends those headers when passthrough headers are
   disabled too, and adds this file and the E2E harness.
3. The fork-only failover commit lets a mixed route try another provider on the
   same request after Antigravity returns a hard quota 429. It records the
   cooldown and can rebind a session to Claude with quota-based session
   affinity. This covers messages, stream startup, and token counting.
   Signed requests, Home mode, keepalives, and Antigravity-only routes use
   upstream's credential rules. Mixed routes with rebind set to `never`
   return the quota error without switching providers. Explicit policy,
   invalid grant, and billing denials remain terminal in the mixed route. If
   the pool is exhausted, the final 429 reports its earliest reset.
4. After a quota 429 allows failover, the proxy skips Antigravity accounts and
   paid credits for the rest of the request, including handler stream startup
   retries.
5. When Antigravity sends the quota 429 after stream startup and the handler
   retries before sending any output, a route that may fail over also skips
   Antigravity accounts and paid credits on that retry.
6. The shared `claude-opus-5-5` route returns a session from Claude to
   higher-priority Antigravity as soon as Antigravity can be tried again. If
   Antigravity still reports quota exhaustion, the request falls back to Claude
   and respects the new cooldown.
7. When every eligible credential for a model is cooling down from an upstream
   `usage_limit_reached` error (upstream issue #6646), `modelCooldownError`
   keeps `code: "model_cooldown"` and adds `type: "usage_limit_reached"`,
   `resets_at`, and `resets_in_seconds` for the earliest pool recovery so Codex
   clients fail fast with `usageLimitExceeded` and surface the reset time to T3
   Code instead of stalling on retries. On the first exhausting 429,
   `poolCooldownTerminalError` also rewrites existing `resets_at` and
   `resets_in_seconds` fields to the pool's earliest deadline.

Known gaps inherited from v8.1.9: the handler's stream startup retry treats a
429 or 403 that Antigravity sends after startup as retryable. Where failover is
not allowed (Antigravity-only routes, keepalives, `never` rebind, strict
denials), that retry can still pick a sibling Antigravity account, as stock
v8.1.9 does. If the retry finds no usable account, the client gets the retry's
503 instead of the original 429 and its reset.

Before proposing commit 1 upstream: for header-carrying executors with
passthrough on, the 429 that exhausts an all-Claude pool sends only status and
reset instead of forwarding the last account's claim and window headers (native
`ClaudeExecutor` 429 errors do not attach response headers, so stock v8.1.9 sent
none there). Open PR #8534 rebuilds claim and window headers from the account
that recovers first. Rebase onto it, or wait for it to land, before opening a
PR.

## Why the fork still exists

v8.1.9 already reports the earliest pool recovery in `Retry-After`, so the
pool deadline code from the v8.0.50 fork is gone. Upstream still has two gaps:

- Unified headers are only sent when `requests.passthrough-headers` is true.
- They are only built when every candidate is a Claude unified cooldown, so a
  mixed-provider pool gets none, and the 429 that exhausts the pool either
  sends none (native `ClaudeExecutor`) or forwards whichever account was tried
  last (header-carrying executors).

Claude Code reports a usage-limit reset only from those headers. Without them,
T3 Code cannot schedule an auto-resume.

Claude Code emits subscription reset events only in OAuth mode. For a local
proxy, pass the proxy's client key as `CLAUDE_CODE_OAUTH_TOKEN`, keep
`ANTHROPIC_BASE_URL` pointed at the proxy, and leave `ANTHROPIC_API_KEY` and
`ANTHROPIC_AUTH_TOKEN` empty in that provider's environment. The same local key
still authenticates to CLIProxy, and no upstream account credential is exposed.

For a pool deadline, the proxy sends only status and reset. It omits a
representative claim because the earliest account may sit in a different
five-hour or seven-day window than the account that answered last.

## Verification

```sh
go build -o cli-proxy-api ./cmd/server
go test ./sdk/api/handlers/claude/ ./sdk/cliproxy/auth/
```

The embedded Codex catalog test for GPT-5.5 audio also fails on clean
v8.1.22. Compare future full-suite failures against the clean tag.

The E2E harness uses fake local accounts and a temporary config. It does not
read provider credentials or contact any provider.

```sh
python3 test/e2e/claude_cooldown.py --binary ./cli-proxy-api \
  --output /tmp/cliproxy-cooldown-check --expect-reset
python3 test/e2e/claude_cooldown.py --binary ./cli-proxy-api \
  --output /tmp/cliproxy-cooldown-mixed --expect-reset --mixed
```

`--mixed` serves the earlier-resetting account from an OpenAI-compatible
provider under the same model name, so the last attempt is the Claude account
with the later reset. Add `--stream`, `--passthrough`, or `--count` to cover
streaming, header passthrough, or token counting. Add
`--claude /opt/homebrew/bin/claude --claude-first` to check that the installed
Claude CLI emits the reset on both the exhausting request and the next one.

To check that an account recovering during a slow failover does not advertise
another account's later unified reset, run the command below. `Retry-After`
still follows upstream there, which keeps the last attempt's hint while another
credential is usable.

```sh
python3 test/e2e/claude_cooldown.py --binary ./cli-proxy-api \
  --output /tmp/cliproxy-cooldown-expired --early-seconds 1 \
  --late-delay 33 --passthrough --expect-expired
```

## Local installation and updates

Build with the Homebrew config default:

```sh
go build -ldflags "-X main.Version=8.1.22+mixed-pool-reset -X main.Commit=$(git rev-parse HEAD) \
  -X main.DefaultConfigPath=/opt/homebrew/etc/cliproxyapi.conf" -o cli-proxy-api ./cmd/server
```

The custom binary replaces the one in the Homebrew Cellar and runs under the
existing Homebrew service. The formula is pinned so `brew upgrade` does not
replace it. Before each swap, the previous binary, config, and a rollback
script are saved under `~/.local/share/cliproxyapi-fork/backups/`.

To update, rebase the fork commits onto the next upstream release, rerun the checks
above, then rebuild and swap. If upstream ships equivalent behavior, run the
oldest rollback script to restore the stock binary, then `brew upgrade
cliproxyapi`.
