# Slim fork

Based on CLIProxyAPI v8.1.32 (`bdfbde680`). Run it with
`requests.passthrough-headers: true` so Claude clients get the
`anthropic-ratelimit-unified-*` headers.

## Upstream PRs carried until they merge

Drop each one when it lands in a release.

- #8534: unified headers on the first pool-exhausted Claude 429.
- #9133: the pool's earliest reset in the terminal 429 body.
- #8575: `usage_limit_reached` and reset fields on Codex `model_cooldown`
  bodies, so Codex stops and prints the reset. Rebased: a configured
  `routing.cooldown.status-code` keeps its own Messages error type.

## Local patch

`fix(fork): report a Claude usage limit for mixed pools out of quota`.
Upstream only builds unified headers when every candidate is a Claude usage
limit. A mixed route, such as an Antigravity alias of a Claude model, now gets
them when every Claude candidate is in a usage limit and every other candidate
has a cooldown of at least 5 minutes that is not a Cloudflare challenge. A
per-minute rate limit anywhere in the pool still sends none. When the other
provider recovers first, headers come from the pool deadline with no Claude
window signals.

The rule lives in `claudeCooldownMetadataForAuths` (first 429 and single-shard
cooldowns) and in the scheduler's `mixedUnavailableErrorLocked` (follow-up 429s
on mixed routes).

This is not proposed upstream. The maintainers limit these headers to Claude
subscription quota (`cb70eacf`), and an Antigravity reset is reported as a
Claude one here.

Known gap, same as upstream: if an account recovers while a slow failover is
still running, passthrough forwards the last account's raw unified headers
(harness `--expect-expired` fails). The v8.1.22 fork suppressed them.

## Dropped from the v8.1.22 fork

- Unified headers with passthrough off: use the config setting instead.
- Same-request Antigravity to Claude failover, and returning Opus sessions to
  Antigravity after its cooldown. A quota 429 from Antigravity now fails that
  request; the retry routes around the cooled account.

## Verify and update

```sh
go build -o test-output ./cmd/server && rm test-output
go test ./sdk/cliproxy/auth/ ./sdk/api/handlers/ ./sdk/api/handlers/claude/
```

The E2E harness lives on the old fork branch:
`git show origin/fix/codex-cooldown-usage-limit:test/e2e/claude_cooldown.py`.
Run it with `--passthrough --expect-reset`, with and without `--mixed`.

To update, branch from the next release tag, cherry-pick whichever carried
PRs are still open plus the local patch, and rerun the checks.
