# ARVoiceIme（Linux 版）

> 本文档位于仓库 `linux/` 目录，以下命令与相对路径均以 `linux/` 为工作目录。

基于 DeepSeek 语音识别 API 的 Ubuntu 语音输入法（Phase 1：Go daemon + Fcitx5 引擎插件）。

## 架构

```
Fcitx5 addon (libardvoice.so, C++)
    │  Unix socket: $XDG_RUNTIME_DIR/arvoice-ime.sock（行分隔 JSON）
    ▼
arvoiced (Go 常驻服务)
    ├─ pw-record 采集 16kHz / 单声道 / 16-bit PCM
    ├─ 最长 120s 自动停止（进入 pending，等待 stop）
    ├─ POST https://api.deepseek.com/v1/tools/asr（重试 429/503/504/网络错误）
    └─ 用户词典后处理（replacements）
```

- **不阻塞 Fcitx5 主循环**：addon 用 `EventLoop::addIOEvent` / `addTimeEvent` 做非阻塞 socket 请求。
- **daemon 串行处理连接**：保证 start/stop/cancel 的顺序语义。
- **识别失败时**：原始 WAV 保存到 `~/.cache/arvoice-ime/failed/`（可用 `failed_save_dir` 修改）。
- **日志不包含转写文本**，仅记录音频时长、电平、请求耗时、字符数。

## 目录

```
cmd/arvoiced          常驻服务
cmd/arvoice-ctl       终端调试工具
internal/config       配置加载、API Key 读取
internal/recorder     pw-record 采集与电平分析
internal/asr          DeepSeek ASR 客户端（WAV 封装、重试）
internal/daemon       状态机与 Unix socket 服务
fcitx5-addon/         Fcitx5 输入法引擎插件（C++，编译为 libardvoice.so）
resources/            Logo 与状态栏图标资源
packaging/            systemd user unit、配置模板
scripts/              build.sh、install-user.sh
scripts/phase0_probe.py  Phase 0 探测脚本
```

## 构建

依赖：Go（`CGO_ENABLED=0`）、cmake、ninja（或 make）、g++、pkg-config、`pw-record`（pipewire-bin）。

```bash
scripts/build.sh
```

若系统没装 Fcitx5 开发头文件（`libfcitx5core-dev` 等），`build.sh` 会用 apt 下载并解压到
`build/fcitx5-devroot`，不需要 sudo。也可以先 `sudo apt install libfcitx5core-dev libfcitx5config-dev libfcitx5utils-dev`。

产物：
- `build/bin/arvoiced`
- `build/bin/arvoice-ctl`
- `build/addon/libardvoice.so`

## 安装（用户目录）

```bash
# 推荐：插件 .so 装到系统 fcitx5 目录（需要 sudo），配置仍在用户目录
scripts/install-user.sh --system-lib

# 或者纯用户目录（需要重新登录使 FCITX_ADDON_DIRS 生效）
scripts/install-user.sh
```

脚本会安装：
- `~/.local/bin/{arvoiced,arvoice-ctl}`
- `~/.config/arvoice-ime/config.json`（若不存在，从模板复制）
- `~/.local/share/fcitx5/addon/ardvoice.conf` 与 `inputmethod/arvoice.conf`
- `~/.local/share/icons/hicolor/*/apps/ard-voice-ime.png`（状态栏图标）
- `~/.config/systemd/user/arvoiced.service`
- 纯用户模式额外写入 `~/.config/environment.d/arvoice.conf`

## 配置

1. API Key（不会打印内容）：

```bash
mkdir -p ~/.config/arvoice-ime
printf '%s\n' 'sk-你的Key' > ~/.config/arvoice-ime/api_key
chmod 600 ~/.config/arvoice-ime/api_key
```

优先级：`--api-key-file` > 环境变量 `DEEPSEEK_API_KEY` > `api_key_file` 配置（默认 `~/.config/arvoice-ime/api_key`）。

2. `~/.config/arvoice-ime/config.json`：

```json
{
  "api_url": "https://api.deepseek.com/v1/tools/asr",
  "api_key_file": "~/.config/arvoice-ime/api_key",
  "max_seconds": 120,
  "request_timeout_seconds": 45,
  "max_attempts": 3,
  "replacements": [
    { "from": "去从", "to": "去重" }
  ],
  "failed_save_dir": "~/.cache/arvoice-ime/failed",
  "toggle_hotkey": "RightCtrl"
}
```

- `replacements` 是对识别结果的**全局字面替换**（按顺序执行），只建议放稳定复现的错字，注意不要误伤正常词。
- `max_seconds` 上限 120（接口限制）。
- `toggle_hotkey` 是 Fcitx5 插件开始/结束录音的快捷键，默认 `RightCtrl`；也支持 `F9`、`Control+Alt+space` 等 Fcitx5 键名。修改后切换一次输入法（或重启 fcitx5）生效。
- 修改配置后重启服务：`systemctl --user restart arvoiced`。

## 启动与使用

```bash
systemctl --user daemon-reload
systemctl --user enable --now arvoiced.service
systemctl --user status arvoiced.service

# 不开 fcitx5 也能先测试 daemon：
arvoice-ctl status
arvoice-ctl start   # 开始录音
arvoice-ctl stop    # 结束并识别，打印文本
arvoice-ctl cancel  # 取消录音
```

启用输入法：

1. 安装插件后重启 fcitx5（`fcitx5 -r -d`，纯用户模式需重新登录）。
2. 打开 `fcitx5-configtool`，把 **ARD Voice IME** 加入输入法组。
3. 切换到该输入法后，光标处会显示一个浮动状态栏：**🎤 语音输入（点击录音）**。
4. **点击浮动状态栏中的按钮**开始录音，按钮变为 **🔴 录音中…（点击结束）**；
   状态提示“录音中…”只显示在浮动面板里，不会出现在目标输入区域。
5. 点击 **🔴** 按钮或按 **Right Ctrl**（`toggle_hotkey`）结束录音并等待识别（约 0.8–2s），
   文本直接插入光标处，按钮恢复为 **🎤**。
6. **Esc** 取消当前录音；提交后处于空闲状态，可再次点击 **🎤** 或按 **Right Ctrl** 开始下一段。
7. 录音中其他按键不会传给应用；已录超过 120s 会自动停止，点击或按 Right Ctrl 仍会提交识别。
8. 失焦或切换到其他输入法时状态栏隐藏，正在进行的录音自动取消。

## 测试

```bash
CGO_ENABLED=0 go test ./...
```

端到端测试（不需要真实 Key）：启动一个本地 HTTP stub 作为 `api_url`，用 `arvoice-ctl start/stop`
验证录音、WAV 封装、后处理与 socket 协议。

## 协议

Unix socket 上每连接一行 JSON 请求，daemon 返回一行 JSON：

| 请求 | 成功响应 | 说明 |
|---|---|---|
| `{"cmd":"start"}` | `{"ok":true,"state":"recording"}` | 启动 pw-record |
| `{"cmd":"stop"}` | `{"ok":true,"state":"idle","text":"...","latency_ms":812,"audio_ms":4200}` | 停止录音并同步等待识别完成（可能耗时数秒） |
| `{"cmd":"cancel"}` | `{"ok":true,"state":"idle"}` | 丢弃当前录音 |
| `{"cmd":"status"}` / `{"cmd":"ping"}` | `{"ok":true,"state":"idle"}` | 查询状态 |

失败响应：`{"ok":false,"state":"idle","error":"..."}`。

## 已知限制（Phase 1）

- 非流式：松手/按 Right Ctrl 后才出字，等待约 0.8–2s。
- 无候选预览与编辑：结果直接提交；错字依赖 `replacements` 或手动修改。
- 录音/识别期间失焦或切换输入法会取消并丢弃结果（不往错误窗口提交）。
- 浮动状态栏依赖 Fcitx5 自带的经典输入面板（classicui，Ubuntu 默认）；使用其他前端或主题时外观可能不同。
- 单用户单实例，daemon 同时只处理一段录音。
- 无离线降级（可后续接本地模型）；无图形配置界面（编辑 JSON）。
- Fcitx5 前端覆盖范围取决于系统 fcitx5 本身（GTK/Qt/Chromium/Electron/终端等）。
