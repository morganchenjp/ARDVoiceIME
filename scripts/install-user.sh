#!/usr/bin/env bash
# 将 ARVoiceIme 安装到当前用户目录：
#   ~/.local/bin/{arvoiced,arvoice-ctl}
#   ~/.local/share/fcitx5/{addon,inputmethod}/arvoice.conf
#   ~/.local/lib/fcitx5/libarvoice.so
#   ~/.config/arvoice-ime/config.json（不存在时从模板复制）
#   ~/.config/systemd/user/arvoiced.service
#
# 用法：
#   scripts/install-user.sh [--system-lib] [--enable-service]
#   --system-lib     用 sudo 把 libarvoice.so 装到系统 fcitx5 插件目录（推荐，
#                    不需要重新登录即可被 fcitx5 找到）
#   --enable-service 同时启用并启动 systemd user 服务 arvoiced.service
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BUILD="$ROOT/build"
SYSTEM_LIB=0
ENABLE_SERVICE=0
for arg in "$@"; do
    case "$arg" in
        --system-lib) SYSTEM_LIB=1 ;;
        --enable-service) ENABLE_SERVICE=1 ;;
        -h|--help) sed -n '2,17p' "$0"; exit 0 ;;
        *) echo "未知参数: $arg" >&2; exit 2 ;;
    esac
done

if [ ! -x "$BUILD/bin/arvoiced" ] || [ ! -f "$BUILD/addon/libarvoice.so" ]; then
    "$ROOT/scripts/build.sh"
fi

BIN_DIR="$HOME/.local/bin"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/fcitx5"
CONF_DIR="$HOME/.config/arvoice-ime"
LIB_DIR="$HOME/.local/lib/fcitx5"
UNIT_DIR="$HOME/.config/systemd/user"

echo "==> 安装程序到 $BIN_DIR"
install -d "$BIN_DIR"
install -m 755 "$BUILD/bin/arvoiced" "$BIN_DIR/arvoiced"
install -m 755 "$BUILD/bin/arvoice-ctl" "$BIN_DIR/arvoice-ctl"

echo "==> 安装配置模板到 $CONF_DIR"
install -d -m 700 "$CONF_DIR"
if [ ! -f "$CONF_DIR/config.json" ]; then
    install -m 600 "$ROOT/packaging/config.example.json" "$CONF_DIR/config.json"
    echo "    已创建 $CONF_DIR/config.json"
else
    echo "    保留已有 $CONF_DIR/config.json"
fi
if [ ! -f "$CONF_DIR/api_key" ]; then
    echo "    注意：尚未创建 $CONF_DIR/api_key"
fi

echo "==> 安装 Fcitx5 配置到 $DATA_DIR"
install -d "$DATA_DIR/addon" "$DATA_DIR/inputmethod"
install -m 644 "$ROOT/fcitx5-addon/arvoice.conf" "$DATA_DIR/addon/arvoice.conf"
install -m 644 "$ROOT/fcitx5-addon/inputmethod/arvoice.conf" "$DATA_DIR/inputmethod/arvoice.conf"

detect_system_addon_dir() {
    local found
    found="$(find /usr/lib /usr/lib64 "/usr/lib/$(gcc -dumpmachine)" \
        -path '*/fcitx5/libpinyin.so' 2>/dev/null | head -1 || true)"
    if [ -n "$found" ]; then
        dirname "$found"
    else
        echo "/usr/lib/$(gcc -dumpmachine)/fcitx5"
    fi
}
SYSTEM_ADDON_DIR="$(detect_system_addon_dir)"

if [ "$SYSTEM_LIB" -eq 1 ]; then
    echo "==> 安装 libarvoice.so 到系统 Fcitx5 插件目录（需要 sudo）"
    sudo install -d "$SYSTEM_ADDON_DIR"
    sudo install -m 755 "$BUILD/addon/libarvoice.so" "$SYSTEM_ADDON_DIR/libarvoice.so"
else
    echo "==> 安装 libarvoice.so 到 $LIB_DIR（用户目录模式）"
    install -d "$LIB_DIR"
    install -m 755 "$BUILD/addon/libarvoice.so" "$LIB_DIR/libarvoice.so"
    install -d "$HOME/.config/environment.d"
    cat > "$HOME/.config/environment.d/arvoice.conf" <<EOF
FCITX_ADDON_DIRS=$LIB_DIR:$SYSTEM_ADDON_DIR
EOF
    echo "    已写入 ~/.config/environment.d/arvoice.conf"
fi

echo "==> 安装 systemd user 服务"
install -d "$UNIT_DIR"
install -m 644 "$ROOT/packaging/arvoiced.service" "$UNIT_DIR/arvoiced.service"

if [ "$ENABLE_SERVICE" -eq 1 ]; then
    echo "==> 启用并启动 arvoiced.service"
    systemctl --user daemon-reload
    systemctl --user enable --now arvoiced.service
fi

cat <<EOF

安装完成。接下来：

1. 配置 API Key（不要提交到仓库）：
   printf '%s\n' 'sk-你的Key' > "$CONF_DIR/api_key" && chmod 600 "$CONF_DIR/api_key"

2. 启动 daemon（如果上面没用 --enable-service）：
   systemctl --user daemon-reload
   systemctl --user enable --now arvoiced.service
   检查状态：systemctl --user status arvoiced.service
   手动测试：$BIN_DIR/arvoice-ctl status

3. 让 fcitx5 重新加载：
EOF
if [ "$SYSTEM_LIB" -eq 1 ]; then
    echo "   fcitx5 -r -d    # 或重新登录"
else
    echo "   需要重新登录（使 ~/.config/environment.d 生效），然后重启 fcitx5。"
    echo "   或改跑：scripts/install-user.sh --system-lib 把插件装到系统目录。"
fi
cat <<EOF
   然后在 fcitx5 配置工具（fcitx5-configtool）中把“语音输入 (DeepSeek)”添加到输入法列表。

4. 使用：切换到“语音输入 (DeepSeek)”后光标处显示浮动状态栏；
   点击 🎤 按钮开始录音，点击 🔴（或按 Enter）结束并插入文字，Esc 取消。
EOF
