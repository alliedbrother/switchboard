#!/usr/bin/env bash
# Runs the Swift tests. With full Xcode plain `swift test` works; the extra flags
# let the Command Line Tools alone find Swift Testing.
set -euo pipefail
cd "$(dirname "$0")"
# The screen journey drives the real hub, so it needs the built testhub (Go).
(cd ../hub && go build -o "$PWD/../apps/.build/testhub" ./cmd/testhub)
export SWITCHBOARD_TESTHUB="$PWD/.build/testhub"
FW=/Library/Developer/CommandLineTools/Library/Developer/Frameworks
if [ -d "$FW/Testing.framework" ] && ! xcode-select -p | grep -q Xcode; then
  exec swift test -Xswiftc -F"$FW" -Xswiftc -Xfrontend -Xswiftc -disable-cross-import-overlays \
    -Xlinker -F"$FW" -Xlinker -rpath -Xlinker "$FW"
fi
exec swift test
