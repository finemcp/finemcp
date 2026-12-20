---
name: Release checklist
about: Track the gates before tagging a release (maintainers)
title: "vX.Y.Z release checklist"
labels: ''
type: Task
assignees: ''
---

<!--
For maintainers. Fill in the version, then set the milestone to it.
Ticking items or closing this issue does not release anything:
a release only happens when a `v*` tag is pushed.
-->

**Version:** `vX.Y.Z`
**Release candidate under test:** `vX.Y.Z-rc.N`, tagged YYYY-MM-DD (the soak starts from this date), or "none" for a patch release without one
**Target date:** YYYY-MM-DD

## Soak checks (on the commit to be tagged)
- [ ] CI green on `main` on all three OSes
- [ ] Security Scan green on a **scheduled** run, not only on pushes. If none fired, run `gh workflow run security.yml --ref main` and find out why
- [ ] `make ci` passes locally (tests, lint, coverage, govulncheck)
- [ ] Fuzz pass, a few minutes per target, no findings. Targets: `FuzzHandleMessage`, `FuzzParseRequestMeta`, `FuzzOpenState`, `FuzzUriTemplateMatches`, e.g.
  `go test -run='^$' -fuzz='^FuzzHandleMessage$' -fuzztime=3m .`

## Interop with the official SDKs
- [ ] `make interop` against the newest TypeScript and Python SDKs (versions: TS ___, Python ___)
- [ ] For each protocol feature or extension added in this release (list them): tested against every SDK that supports it, including
  - [ ] the normal path
  - [ ] failure paths: client without the needed capability, unknown IDs, cancellation
- [ ] Features no SDK supports yet are named in the release notes ("covered only by finemcp's own tests")
- [ ] MCP conformance suite (`@modelcontextprotocol/conformance`, pinned version ___): result and skipped scenarios noted here

## Error paths
- [ ] Each failure mode returns the same error code and data on every path (direct call or task; every transport: stdio, Streamable HTTP, SSE, HTTP), with a test for each

## Findings after the last release candidate
Every bug found after the last rc is listed here, and the maintainer decides **ship** or **fix first**. Anyone may recommend, but only the maintainer decides. A fix needs a new rc and restarts the soak.

| Finding (issue) | Severity | Decision (ship / fix first) | Decided by |
|---|---|---|---|
| | | | |

## Docs and site
- [ ] Docs in `docs/` and the migration guide cover every user-visible and breaking change
- [ ] Release notes drafted in a comment on this issue: highlights, breaking changes with migration steps, security, deprecations, compatibility (the SDK versions tested)
- [ ] finemcp.dev: blog posts and pages that name a version are updated

## Release
- [ ] No open issue in this milestone, other than this one
- [ ] Maintainer tags `vX.Y.Z` (signed) and pushes the tag:
  `git tag -s vX.Y.Z -m "vX.Y.Z" && git push origin vX.Y.Z`
- [ ] Release workflow green; the assets and `checksums.txt` are attached and their checksums verified
- [ ] GitHub release text replaced with the release notes (GoReleaser leaves it empty); marked Latest, not a pre-release (stable releases):
  `gh release edit vX.Y.Z -R finemcp/finemcp --notes-file notes.md`
- [ ] `go list -m github.com/finemcp/finemcp@vX.Y.Z` resolves through proxy.golang.org
- [ ] finemcp.dev redeployed, only after the release text is final (the site builds `/releases/vX-Y-Z/` from it, and deploys only on push):
  `gh workflow run deploy.yml -R finemcp/finemcp.dev --ref main`; then check that `/releases/vX-Y-Z/` is live and the earlier release pages are still there
- [ ] Slack release message posted by the Notify workflow

## After the release
- [ ] Temporary CI or schedule changes made for this release are reverted
- [ ] Follow-up issues opened, with type, labels, assignee and milestone set
- [ ] This issue closed with a summary: tag, assets, SDK results, website link
