# Release higgs

Use a clean checkout with the pinned Go toolchain and GitHub CLI. Set `VERSION` to an unused tag such as `v1.2.3`.

```bash
set -eu
go mod verify
go vet ./...
go test -race ./...
govulncheck ./...
version=${VERSION:?Set VERSION to a new release tag}
repo=higgsfield-ai/higgs-weights-cli
bash scripts/build.sh "$version"
bash scripts/package.sh
git diff -- tools/install.sh
HOME="$(mktemp -d)" sh dist/install.sh --offline
gh release create "$version" -R "$repo" --draft --target "$(git rev-parse HEAD)" --title "higgs $version" dist/higgs-* dist/install.sh dist/SHA256SUMS LICENSE
```

Compare the asset digests against the local build. Include the installer SHA-256 in the release notes. Commit the generated installer, push it to main and publish the draft targeting that commit. Use a new tag for every published build.

To install offline, copy install.sh and the corresponding higgs-OS-ARCH asset into one directory and run `bash install.sh --offline`. Verify the installer digest independently before automation.

## License

Attach the root [Apache License 2.0](LICENSE) to every CLI release.

## API integration

Production uses `https://platform.higgsfield.ai`. `HIGGS_ENV=dev` selects `https://dev-api.higgsfield.com` with a separate keyring entry. An explicit `HIGGSFIELD_API_KEY` overrides either entry.

Pin the tree revision and keep the original file indices when filtering. Each `POST /sign/{revision}` authorizes one 256 MiB block or the final partial block. The client forwards the signed range headers only to `https://magi.higgs.ai`. The API key stays on API requests. Verify HTTP 206, exact Content-Range, expired signature renewal, resume and the final SHA-256. Signed bytes count against the daily allowance, including renewals.

Before general availability, verify the origins, account permissions and the full inventory on the deployed service. Exercise all four platforms and arrange release signing.
