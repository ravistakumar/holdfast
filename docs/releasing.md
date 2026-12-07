# Releasing Holdfast

For maintainers. A release is a tag `vX.Y.Z` on `main`. Pushing the tag
builds everything and publishes nothing a user can install before a
maintainer has looked at it.

## What the automation does

| Workflow | Trigger | Result |
|---|---|---|
| [`release.yml`](../.github/workflows/release.yml) | push of a tag `v*` | Tests; prebuilt binaries for Linux and macOS (amd64, arm64) with `SHA256SUMS` and build provenance, on a GitHub release created as a **draft**; the Docker image pushed to `ghcr.io/ravistakumar/holdfast` (`X.Y.Z`, `X.Y`, `latest`) with provenance and an SBOM |
| `release.yml` | run by hand | Dry run: the same builds and checks, nothing released or pushed; the binaries are kept as a workflow artifact for a week |
| [`publish-sdks.yml`](../.github/workflows/publish-sdks.yml) | run by hand, with a published tag | `holdfast-sdk` to PyPI and npm by trusted publishing (OIDC); no tokens are stored |
| MCP Registry | by hand, with `mcp-publisher` | The entry described by [`server.json`](../server.json) |

`make release-check` (also the first step of both workflows) fails unless
the tag, the SDK versions, `server.json` and the newest `CHANGELOG.md`
section all say the same version. `make dist` builds the release archives
locally; the same commit and Go version give byte-identical archives.

Windows binaries are not shipped: the test suite there is still an
experimental CI job. `go install` works on Windows for those who want to try.

## Once, before the first release

These need the maintainer's own accounts and cannot be done from CI.

1. **PyPI:** add a pending trusted publisher for the project `holdfast-sdk`
   (owner `ravistakumar`, repository `holdfast`, workflow
   `publish-sdks.yml`, environment `pypi`). A pending publisher does not
   reserve the name; the first upload does.
2. **npm:** trusted publishing is configured on an existing package, so
   publish the first version by hand from a clone (`npm login`, then
   `npm publish` in `sdk/typescript`), then add a trusted publisher for
   `holdfast-sdk` (workflow `publish-sdks.yml`, environment `npm`). A new
   trusted publisher must be used within two days.
3. **GitHub environments** `pypi` and `npm` (Settings, Environments), ideally
   limited to tags `v*` and requiring a reviewer.
4. **GHCR:** after the first image push, check that the package
   `ghcr.io/ravistakumar/holdfast` is public (Package settings); the MCP
   Registry and `docker pull` need it public.

## Each release

1. On `main`, with CI green: move the `[Unreleased]` entries into a
   `## [X.Y.Z] - YYYY-MM-DD` section of `CHANGELOG.md`, bump the versions
   that `make release-check` lists, and make the install instructions in
   the README, `docs/running.md` and the SDK READMEs match what will ship.
   `make check`, then commit.
2. Run `release.yml` by hand on `main` (dry run). It is optional only when
   neither `release.yml` nor `publish-sdks.yml` has changed since the last
   release, since both run only on a tag or by hand and CI never exercises
   them. **For the release after 0.1.0 it is required:** the actions both
   use were moved to new major versions after 0.1.0 shipped. Only the dry
   run checks `release.yml`. `publish-sdks.yml` is checked for the first
   time when it runs for that release, so watch its build job.
3. `git tag -s vX.Y.Z -m "Holdfast X.Y.Z"` and `git push origin vX.Y.Z`.
4. Wait for `release.yml`. Check the draft release, its archives and
   checksums, and the image; replace the notes with the release notes.
5. Publish the draft release.
6. Run `publish-sdks.yml` with the tag.
7. MCP Registry: `mcp-publisher login github`, then `mcp-publisher publish`
   from the tagged checkout (it reads `server.json`). Verify the
   `mcp-publisher` download as the registry's documentation describes.

## Verifying a release

```bash
sha256sum --check SHA256SUMS            # shasum -a 256 -c SHA256SUMS on macOS
gh attestation verify holdfast_X.Y.Z_linux_amd64.tar.gz --repo ravistakumar/holdfast
gh attestation verify oci://ghcr.io/ravistakumar/holdfast:X.Y.Z --repo ravistakumar/holdfast
```
