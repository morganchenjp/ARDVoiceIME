#!/usr/bin/env bash
# 构建 arvoiced / arvoice-ctl 与 Fcitx5 插件 libardvoice.so。
# 只需要 Go、cmake、g++/ninja、pkg-config；若系统未安装 Fcitx5 开发头文件，
# 会自动从 apt 下载开发包并解压到 build/fcitx5-devroot（不需要 sudo）。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BUILD="$ROOT/build"

mkdir -p "$BUILD/bin"

echo "==> 构建 Go 程序（CGO_ENABLED=0）"
(
    cd "$ROOT"
    CGO_ENABLED=0 go build -trimpath -o "$BUILD/bin/arvoiced" ./cmd/arvoiced
    CGO_ENABLED=0 go build -trimpath -o "$BUILD/bin/arvoice-ctl" ./cmd/arvoice-ctl
)

echo "==> 构建 Fcitx5 插件"
if pkg-config --exists Fcitx5Core 2>/dev/null; then
    ADDON_ENV=()
else
    DEVROOT="$BUILD/fcitx5-devroot"
    DEBS="$DEVROOT/debs"
    mkdir -p "$DEBS"
    if [ ! -d "$DEVROOT/root/usr/include/Fcitx5" ]; then
        echo "    未找到 Fcitx5Core 开发头文件，下载开发包到 $DEVROOT"
        (
            cd "$DEBS"
            apt-get download libfcitx5core-dev libfcitx5config-dev libfcitx5utils-dev
        )
        for deb in "$DEBS"/*.deb; do
            dpkg-deb -x "$deb" "$DEVROOT/root"
        done
        LIBDIR="$DEVROOT/root/usr/lib/$(gcc -dumpmachine)"
        # 开发包里的 .so 软链接可能指向未解压的版本化库，用系统已安装的库补全。
        for link in "$LIBDIR"/libFcitx5*.so; do
            [ -e "$link" ] && continue
            [ -L "$link" ] || continue
            target="$(readlink "$link")"
            sys="$(ldconfig -p | awk -v t="$target" '$1==t {print $NF; exit}')"
            if [ -z "$sys" ]; then
                echo "错误：系统中找不到 $target（需要已安装 fcitx5 运行库）" >&2
                exit 1
            fi
            ln -sf "$sys" "$link"
        done
    fi
    LIBDIR="$DEVROOT/root/usr/lib/$(gcc -dumpmachine)"
    ADDON_ENV=(
        "PKG_CONFIG_PATH=$LIBDIR/pkgconfig"
        "PKG_CONFIG_SYSROOT_DIR=$DEVROOT/root"
        "LIBRARY_PATH=$LIBDIR${LIBRARY_PATH:+:$LIBRARY_PATH}"
    )
fi

ADDON_BUILD="$BUILD/addon"
rm -rf "$ADDON_BUILD"
env "${ADDON_ENV[@]}" cmake -S "$ROOT/fcitx5-addon" -B "$ADDON_BUILD" -G Ninja \
    -DCMAKE_BUILD_TYPE=Release -DCMAKE_SKIP_RPATH=ON >/dev/null
env "${ADDON_ENV[@]}" cmake --build "$ADDON_BUILD"

echo
echo "构建完成："
echo "  $BUILD/bin/arvoiced"
echo "  $BUILD/bin/arvoice-ctl"
echo "  $ADDON_BUILD/libardvoice.so"
