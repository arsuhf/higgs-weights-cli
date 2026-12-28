#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../dist"
version=$(cat version)
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || exit 2
if command -v sha256sum >/dev/null; then
  checksum=(sha256sum)
else
  checksum=(shasum -a 256)
fi
expressions=(-e "s/^version=.*/version=$version/")
for platform in darwin-arm64 darwin-amd64 linux-arm64 linux-amd64; do
  digest=$("${checksum[@]}" < "higgs-$platform")
  digest=${digest%% *}
  [[ $digest =~ ^[0-9a-f]{64}$ ]]
  expressions+=(-e "s/^  higgs-$platform).*/  higgs-$platform) expected=$digest ;;/")
done
sed "${expressions[@]}" ../tools/install.sh > install.sh
sh -n install.sh
sed '1,2d;$d' install.sh | bash -n
cp install.sh ../tools/install.sh
"${checksum[@]}" install.sh higgs-{darwin,linux}-{amd64,arm64} > SHA256SUMS
cat SHA256SUMS
