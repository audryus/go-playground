#!/usr/bin/env bash
# Builds mcpfs (once) and the Go server, mounts the server with mcpfs, shows
# the mount from the shell and from Go, then unmounts.
#
#   ./mcpfs/run.sh          # demo
#   ./mcpfs/run.sh test     # same setup, then runs go test ./mcpfs -v (incl. the FUSE test)
#   ./mcpfs/run.sh shell    # mount and drop you into a shell inside it; exit to unmount
#   ./mcpfs/run.sh mount [DIR]  # mount at DIR (default /tmp/mcpfs) until Ctrl-C
set -euo pipefail

here=$(cd -- "$(dirname -- "$0")" && pwd)
repo=$(dirname -- "$here")
src=$here/.build/mcpfs
fusefs=$src/target/release/mcpfs-fusefs

# 1. Build mcpfs (Rust) the first time.
if [[ ! -x $fusefs ]]; then
    [[ -d $src ]] || git clone --depth 1 https://github.com/openai/mcpfs "$src"
    (cd "$src" && cargo build --workspace --locked --release)
fi

if [[ ${1-} == test ]]; then
    cd "$repo" && MCPFS_FUSEFS=$fusefs exec go test ./mcpfs -v
fi

# 2. Build our Go MCP server.
work=$(mktemp -d)
server=$work/server
mount=$work/mnt
mkdir "$mount"
(cd "$repo" && go build -o "$server" ./mcpfs)

# Mount at a fixed path in the foreground until Ctrl-C (e.g. for an agent).
if [[ ${1-} == mount ]]; then
    target=${2:-/tmp/mcpfs}
    mkdir -p "$target"
    trap 'cd /; fusermount3 -uz -- "$target" 2>/dev/null; rm -rf "$work"' EXIT
    echo "Mounted at $target (Ctrl-C to unmount)"
    "$fusefs" mount stdio:// "$target" --resource 'shout://hello' -- "$server" -mode server
    exit
fi

cleanup() {
    cd /  # can't unmount while our cwd is inside the mount
    if mountpoint -q "$mount"; then
        fusermount3 -u -- "$mount" || fusermount3 -uz -- "$mount"
    fi
    if [[ -n ${pid-} ]]; then
        kill "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT

# 3. Mount. mcpfs-fusefs runs in the foreground and starts our server as a
#    child process (stdio transport), like Claude Code would. --resource asks
#    for one concrete URI from the shout://{word} template.
"$fusefs" mount stdio:// "$mount" --resource 'shout://hello' -- "$server" -mode server &
pid=$!
for _ in $(seq 100); do mountpoint -q "$mount" && break; sleep 0.1; done
mountpoint -q "$mount" || { echo "mount did not come up" >&2; exit 1; }

if [[ ${1-} == shell ]]; then
    echo "Mounted at $mount. Try: ls -R; tools/add --help; tools/add --a 1 --b 2; ./search go"
    (cd "$mount" && "${SHELL:-bash}") || true
    exit
fi

step() { printf '\n\033[1m$ %s\033[0m\n' "$*"; }
cd "$mount"

step 'find .';                       find . | sort
step 'cat resources/notes/go/channels.md'; cat resources/notes/go/channels.md
step 'cat resources/shout/hello';    cat resources/shout/hello
step "getfattr -d -m '^user\.mcp\.' resources/notes/go/channels.md"
getfattr -d -m '^user\.mcp\.' resources/notes/go/channels.md 2>/dev/null
step 'tools/add --help';            tools/add --help
step 'tools/add --a 2 --b 3';        tools/add --a 2 --b 3
step "echo '{\"text\":\"hello mcp world\"}' | tools/word_count --pretty"
echo '{"text":"hello mcp world"}' | tools/word_count --pretty
step "tools/divide '{\"a\":1,\"b\":0}' || echo \"exit \$?\""
tools/divide '{"a":1,"b":0}' || echo "exit $?"
step './search --resources go';      ./search --resources go

step "go run ./mcpfs -mode explore -mount $mount"
cd "$repo" && go run ./mcpfs -mode explore -mount "$mount"
