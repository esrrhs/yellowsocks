#!/usr/bin/env bash
# Local macOS build script using go.work + `-tags "desktop,production,split"`.
# Avoids forgetting the `split` build tag (which disables split-routing and
# falls back to global proxy) and avoids Wails hitting private repo sumdb.
#
# Usage:
#   ./macos/rebuild-local.sh                  # build & sign only
#   ./macos/rebuild-local.sh --restart        # build, sign & restart GUI
#   ./macos/rebuild-local.sh --install-helper # also update root TUN helper (admin prompt)
#   ./macos/rebuild-local.sh --all            # build, sign, update helper & restart GUI
set -euo pipefail

cd "$(dirname "$0")"

do_restart=false
do_helper=false
for arg in "$@"; do
    case "$arg" in
        --restart) do_restart=true ;;
        --install-helper) do_helper=true ;;
        --all)
            do_restart=true
            do_helper=true
            ;;
        -h|--help)
            sed -n '2,10p' "$0"
            exit 0
            ;;
        *)
            echo "Unknown option: $arg" >&2
            exit 1
            ;;
    esac
done

# 二进制安装到 home 下的独立目录，不再写进仓库 build/（仓库只保留 wails 打包所需的
# 图标与 Info.plist 模板）。首次部署时用 macos/wails.json 打包出的 bundle 结构初始化该目录。
APP_DIR="/Applications/YellowSocks.app"
MACOS_DIR="${APP_DIR}/Contents/MacOS"
mkdir -p "${MACOS_DIR}"
DATA_DIR="${HOME}/Library/Application Support/YellowSocks"
HELPER_DST="/Library/PrivilegedHelperTools/com.yellowsocks.tun-helper"
HELPER_STDERR="${DATA_DIR}/yellowsocks-tun-helper.stderr"

version=$(cat ../VERSION 2>/dev/null || echo "")
commit=$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")
if [ -n "$(git status --porcelain --untracked-files=no 2>/dev/null)" ]; then
    commit="${commit}-dirty"
fi
built=$(date '+%Y-%m-%d %H:%M:%S')

ldflags="-X github.com/esrrhs/yellowsocks/core/version.GitCommit=${commit}"
ldflags="${ldflags} -X \"github.com/esrrhs/yellowsocks/core/version.BuildTime=${built}\""
if [ -n "${version}" ]; then
    ldflags="-X github.com/esrrhs/yellowsocks/core/version.Version=${version} ${ldflags}"
fi

echo "==> Building YellowSocks ${version:-(default)} (${commit}, ${built}) with tags: desktop,production,split"
CGO_LDFLAGS="-framework UniformTypeIdentifiers" \
    go build -tags "desktop,production,split" -trimpath -ldflags "${ldflags}" \
    -o "${MACOS_DIR}/yellowsocks-gui" .

echo "==> Building watchdog and privileged TUN helper"
(cd .. && CGO_ENABLED=0 go build -trimpath \
    -o "${MACOS_DIR}/yellowsocks-watchdog" ./watchdog)
go build -trimpath -o "${MACOS_DIR}/yellowsocks-tun-helper" ./tunhelper

echo "==> Signing bundle"
codesign --force --sign - "${MACOS_DIR}/yellowsocks-watchdog"
codesign --force --sign - "${MACOS_DIR}/yellowsocks-tun-helper"
codesign --force --deep --sign - "${APP_DIR}"

if [ "${do_helper}" = true ]; then
    echo "==> Updating privileged TUN helper (admin dialog)"
    helper_src="$(pwd)/${MACOS_DIR}/yellowsocks-tun-helper"
    osascript -e "do shell script \"cp \\\"${helper_src}\\\" \\\"${HELPER_DST}\\\" && truncate -s 0 \\\"${HELPER_STDERR}\\\" && launchctl kickstart -k system/com.yellowsocks.tun-helper\" with administrator privileges"
fi

if [ "${do_restart}" = true ]; then
    echo "==> Restarting yellowsocks-gui"
    pkill -f "yellowsocks-watchdog" 2>/dev/null || true
    pkill -9 -f "yellowsocks-gui" 2>/dev/null || true
    sleep 1
    mkdir -p "${DATA_DIR}"
    # Launch the freshly built binary from DATA_DIR so GeoLite2-Country.mmdb is found.
    # MACOS_DIR is absolute (the bundle lives in /Applications); prefixing it
    # with $(pwd) produced a path that does not exist, so nohup failed
    # silently and left the app killed but not restarted.
    gui_bin="${MACOS_DIR}/yellowsocks-gui"
    (
        cd "${DATA_DIR}"
        nohup "${gui_bin}" >/dev/null 2>&1 &
    )
    echo "==> Started ${gui_bin}"
fi

echo "==> Done"
