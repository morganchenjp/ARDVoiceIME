# ARVoiceIme 设计文档

- 项目：ARVoiceIme —— 基于 DeepSeek 语音识别 API 的 Ubuntu 语音输入法
- 文档日期：2026-12-18
- 当前状态：Phase 0（可行性验证）完成，Phase 1（Go daemon + Fcitx5 插件）已实现并完成构建/单元测试/本地集成测试
- 目标环境：Ubuntu（GNOME Wayland）+ Fcitx5 + PipeWire

---

## 1. 概述

### 1.1 目标

在 Ubuntu 桌面提供一个随时可用的中文/中英混合语音输入法：

- 切换到“ARD Voice IME”输入法后，在光标处显示浮动状态栏（麦克风按钮）；
- 点击麦克风按钮或按 Right Ctrl（可配置）开始录音，录音中按钮变为录音图标，再点击（或再按快捷键）结束；
- 调用 DeepSeek ASR 接口把音频转写为文字，直接插入当前光标位置；
- 通过可配置的 `replacements` 修正稳定复现的同音/术语错字；
- 保持低成本（按音频时长计费，日常使用每月约 ¥10 量级）。

### 1.2 非目标（Phase 1 范围外）

- 实时流式识别（DeepSeek ASR 接口本身不支持流式）；
- 离线识别 / 本地模型降级；
- 候选词编辑界面、语音指令、标点/格式自定义；
- 跨平台（仅 Ubuntu + Fcitx5）；
- 图形化配置界面（Phase 1 使用 JSON 配置）。

### 1.3 关键决策摘要

| 决策 | 选择 | 理由 |
|---|---|---|
| 输入注入方式 | Fcitx5 输入法引擎 + `commitString` | 不依赖剪贴板/uinput，Wayland 下可靠；复用用户现有 fcitx5 前端配置 |
| 进程划分 | Go daemon（录音/ASR）+ 薄 C++ 插件 | 网络、音频、状态机逻辑放 Go；插件只做事件转发与提交 |
| 插件与 daemon 通信 | Unix socket + 行分隔 JSON | 解耦、可独立测试、权限 0600 |
| 录音工具 | 外部 `pw-record` 子进程 | 无需 CGO、无需引入音频库；输出 16k/mono/s16 原始 PCM |
| 触发方式 | 浮动状态栏按钮点击（主）+ Right Ctrl/Esc（键盘快捷键，Right Ctrl 可在 config.json 配置） | 符合 Wayland 无全局热键限制；点击操作直观 |
| 状态展示 | Fcitx5 浮动面板（preedit + 候选按钮），不设置 `clientPreedit` | 不在目标输入区域插入提示文字，避免污染文本框 |
| 错误修正 | `replacements` 全局字面替换 | 接口无热词/上下文参数，零额外时延修正已知错字 |

---

## 2. 背景与 Phase 0 可行性验证

### 2.1 DeepSeek 语音识别 API 规格

来源：DeepSeek API Docs（2026-11-13 随“全家桶 API”开放）。

| 项目 | 规格 |
|---|---|
| 接口 | `POST https://api.deepseek.com/v1/tools/asr` |
| 鉴权 | `Authorization: Bearer <API Key>` |
| 请求体 | `multipart/form-data`，字段 `file` |
| 音频格式 | 16 位 PCM WAV（8000/16000/22050/24000/32000/44100/48000 Hz）或 Ogg Opus；双声道只识左声道 |
| 大小限制 | 最大 8 MiB，上传需在 10 分钟内完成 |
| 时长限制 | 单次最长 120 秒 |
| 流式 | **不支持**，一次请求发送完整音频，返回完整文本 |
| 语种 | 自动识别（中文、粤语、英语、日语、韩语等 21 种）；无语言参数 |
| 可调参数 | 无 prompt / 热词 / 标点开关 |
| 响应 | `{ "request_id", "text", "duration_ms" }` |
| 错误码 | 400 / 408 / 413 / 429（并发 > 50）/ 503 / 504 |
| 价格 | 刊例价 ¥0.78/小时；限时 5 折 ¥0.39/小时；按秒计费（不足 1 秒按 1 秒） |

### 2.2 探测工具（`scripts/phase0_probe.py`）

仅依赖 Python 标准库 + `pw-record` + `ffmpeg`（文件模式）：

- 支持交互式 push-to-talk（终端按 Enter 开始/结束）、固定时长、已有音频文件三种模式；
- 采集 16k/单声道/s16 PCM 后封装 WAV；
- 统计电平（RMS dBFS、峰值、削波比例）、请求往返耗时、`duration_ms`、字数/秒、费用；
- 429/503/504/网络错误指数退避重试 3 次；
- 产物保存到 `~/.cache/arvoice-probe/<时间戳>/`（`run*.wav` + `results.jsonl`），便于回听核对。

### 2.3 实测数据汇总

四轮测试，共 12 次请求，全部成功（无重试失败）：

| 轮次目录 | 录音次数 | 电平状态 | 音频总长 | 请求往返耗时 | 识别结果要点 |
|---|---|---|---|---|---|
| `20261218-220710` | 3 | 严重削波 1.6%–2.9%，RMS -8.4 ~ -10.2 dBFS，峰值触顶 | 17.02 s | 751–1887 ms（中位 1549） | 2/3 正确；`去重 → 驱虫`（1 次） |
| `20261218-221050` | 3 | 无削波，但偏小（RMS -44.7 ~ -46.4 dBFS，峰值 ≈ -20 dBFS） | 13.03 s | 801–827 ms（中位 815） | 2/3 正确；`去重 → 去从`（1 次） |
| `20261218-221218` | 3 | 同上（RMS ≈ -45 dBFS） | 32.78 s | 785–1355 ms（中位 852） | 3/3 正确（17.4 s 技术长句、数字规整、中英混） |
| `20261218-221703`（音量 0.35） | 3 | 理想区间：RMS -23.1 ~ -25.3 dBFS，峰值 -7.1 / -0.0 / -6.4 dBFS，削波 ≤0.01% | 14.74 s | 712–1230 ms（中位 771） | 2/3 正确；`去重 → 去从`（1 次） |

典型识别样例（均一次成功）：

| 输入场景 | 识别文本 |
|---|---|
| 中英混 | `要能够支持按tag或者category来过滤post。` |
| 专有名词 | `Markdown的编辑可以提供类似Typora的所见即所得的效果吗？` |
| 长句技术内容（17.4 s） | `探测和预警，从宏观到微观的极早期感知。锂电池热失控是一个渐进过程，消防设计必须在冒烟产气阶段就介入，而非等到明火出现。` |
| 数字与专名 | `3250块。我的姓名陈家平，地点南京。`（“三千五百二十”被规整为“3250”） |
| 中英混岗位 | `对integration lead的岗位的理解。` |
| 含术语短句 | `创建新tag时，要自动去重。`（正确 2 次）/ `创建新tag时，要自动去从。`（错误 1 次） |

### 2.4 Phase 0 结论

1. **时延**：短句约 0.7–0.85 s，长句 17 s 约 1.35 s；交互体验成立。
2. **质量**：标点、数字规整、中英混排、专名、长句断句表现良好；12 次中 9 次完全正确，3 次均为同一句中的“去重”错字。
3. **电平问题**：最初默认音量（0.43）导致削波；0.15 时偏小；0.35 进入理想区间。daemon 需记录电平并在静音/削波时提示。
4. **遗留问题**：“去重”在最佳电平下仍约 1/3 概率被识别为“去从”（三轮不同电平均出现），说明是模型在无上下文/热词条件下的固有歧义，与采集无关；通过 `replacements` 后处理解决。
5. **成本**：12 次共 77.57 s 音频，刊例费用约 ¥0.0168；折合 ¥0.78/小时（刊例）/ ¥0.39/小时（折扣）。每天 30 分钟、每月 15 小时约 ¥11.7/月（刊例）。

---

## 3. 总体架构

```
┌──────────────────────────── Fcitx5 进程 ────────────────────────────┐
│  VoiceEngine (libardvoice.so, C++)                                    │
│  ├─ 输入法生命周期：activate / deactivate / reset / keyEvent         │
│  ├─ 浮动面板：CandidateList 中一个可点击按钮（🎤 / 🔴 / 识别中）       │
│  ├─ 非阻塞 Unix socket 客户端（EventLoop addIOEvent/addTimeEvent）    │
│  └─ commitString() 把识别文本提交到当前输入框                         │
└───────────────────────────────┬──────────────────────────────────────┘
                                │ Unix socket
                                │ $XDG_RUNTIME_DIR/arvoice-ime.sock (0600)
                                │ 行分隔 JSON：start / stop / cancel / status
┌───────────────────────────────▼──────────────────────────────────────┐
│  arvoiced (Go, CGO_ENABLED=0)                                        │
│  ├─ 串行连接处理（保证 start/stop/cancel 顺序）                       │
│  ├─ 状态机：idle → recording → (pending) → transcribing → idle       │
│  ├─ recorder：pw-record 子进程采集 16k/mono/s16 PCM，电平分析         │
│  ├─ asr.Client：WAV 封装、multipart POST、重试、错误映射              │
│  ├─ replacements：用户词典字面替换                                    │
│  └─ 失败录音落盘 ~/.cache/arvoice-ime/failed/                         │
└───────────────────────────────┬──────────────────────────────────────┘
                                │ HTTPS POST /v1/tools/asr
                                ▼
                      DeepSeek ASR API（云端）
```

设计要点：

- **插件不阻塞主循环**：所有 socket 连接/读写/超时都通过 fcitx5 `EventLoop` 的非阻塞 IO 与一次性定时器完成；ASR 等待期间界面仍可响应。
- **daemon 串行处理连接**：一次只处理一个连接（`stop` 会等待 ASR 完成，可能 1–2 s）；避免 `start`/`cancel` 竞态。
- **插件侧用 generation 计数（`gen_`）丢弃过期回调**：失焦/取消后旧请求的回调不会错误修改状态或提交文本。
- **提示不进入目标区域**：只设置 `InputPanel::preedit`，不设置 `clientPreedit`、不调用 `updatePreedit()`。

---

## 4. 组件设计

### 4.1 `arvoiced`（`cmd/arvoiced`）

启动流程：

1. 解析参数：`-config`（默认 `~/.config/arvoice-ime/config.json`）、`-socket`、`-api-url`、`-api-key-file`、`-version`；
2. `config.Load()` 读取配置并校验（`max_seconds` 必须在 1..120）；
3. `config.LoadAPIKey()` 读取 Key（`--api-key-file` > `DEEPSEEK_API_KEY` > 配置的 `api_key_file`）；
4. 创建 `asr.Client`（HTTP 超时、最大尝试次数、keep-alive Transport）；
5. `daemon.Listen()`：清理残留 socket、监听、`chmod 0600`；若已有实例在监听则报错退出；
6. 监听 SIGINT/SIGTERM，触发 `Daemon.Close()` 清理录音与 socket；
7. 进入 `Serve()` 循环串行处理连接。

日志输出到 stderr（systemd journal 可查），格式 `arvoiced: <时间> <消息>`，**不输出转写文本和 API Key**。

### 4.2 配置（`internal/config`）

默认值：

| 字段 | 默认值 | 说明 |
|---|---|---|
| `api_url` | `https://api.deepseek.com/v1/tools/asr` | 可指向本地 stub 做测试 |
| `api_key_file` | `~/.config/arvoice-ime/api_key` | 支持 `~` 展开 |
| `socket` | `$XDG_RUNTIME_DIR/arvoice-ime.sock`，否则 `/tmp/arvoice-ime-<uid>.sock` | 与插件一致 |
| `max_seconds` | 120 | 上限 120，达到后自动停止进入 pending |
| `request_timeout_seconds` | 45 | 单次 ASR HTTP 超时 |
| `max_attempts` | 3 | 含首次在内 |
| `replacements` | `[]` | `[{"from":"去从","to":"去重"}]`，按顺序全局替换 |
| `failed_save_dir` | `~/.cache/arvoice-ime/failed` | 失败 WAV 保存目录，空则禁用 |
| `toggle_hotkey` | `RightCtrl` | Fcitx5 插件开始/结束录音的快捷键（支持 `RightCtrl`、`LeftCtrl`、`CapsLock`、`F9`、`Control+Alt+space` 等） |

Key 文件读取时若权限包含 group/other 位（`mode & 077 != 0`）会在 stderr 打印警告，但不会打印 Key 内容。

### 4.3 录音器（`internal/recorder`）

- `Start()`：查找 `pw-record`，创建临时文件 `arvoice-rec-*.raw`，启动：
  ```
  pw-record --rate 16000 --channels 1 --format s16 <rawPath>
  ```
  后台 goroutine 执行 `cmd.Wait()`。
- `Stop()`：向子进程发送 SIGINT，最多等待 3 s（超时则 SIGKILL），读取原始 PCM，删除临时文件；
  - 空数据时返回错误并附带 `pw-record` stderr；
  - 奇数长度字节截断 1 字节；
  - 时长按 `len(pcm) / 32000` 秒计算（不依赖墙钟）。
- `Abort()`：发送 SIGINT / 超时 SIGKILL 并删除文件。
- `Analyze()`：计算 RMS、峰值、dBFS、触顶采样数。
- 静音阈值：峰值 < 300（约 -40 dBFS）判定为“未检测到声音”。
- 达到 `max_seconds` 时由 daemon 计时器自动停止并进入 `pending` 状态，等待客户端 `stop` 触发识别；超出部分按 `max_seconds * 32000` 字节截断。

为什么用 `pw-record` 子进程而不是音频库：

- 遵循项目 Go 构建 `CGO_ENABLED=0`；
- PipeWire 默认做重采样，直接得到 16k/mono/s16，无需 ffmpeg 转码；
- 进程隔离：采集异常不会影响 daemon 主逻辑。

### 4.4 ASR 客户端（`internal/asr`）

- `WAVFromPCM16(pcm, 16000, 1)`：构造标准 44 字节 RIFF/WAVE 头（PCM=1、16-bit、单声道）；
- 发送前校验：非空、偶数长度、时长 ≤ 120 s、WAV ≤ 8 MiB；
- multipart 字段名 `file`，文件名 `audio.wav`，Content-Type `audio/wav`；
- `http.Client`：超时由 `request_timeout_seconds` 控制，Transport 启用 keep-alive / HTTP2；
- 重试策略：
  - 可重试：网络错误（含超时）、HTTP 429 / 503 / 504；
  - 不重试：HTTP 400 / 401 / 402 / 408 / 413 / 500 等；
  - 退避：`RetryBase * 2^(attempt-1)`，上限 8 s，默认最多 3 次；
- 错误映射为中文提示：
  - 400 音频格式不符合要求或缺少 file 字段
  - 401 API Key 无效或未授权
  - 402 账户余额不足
  - 408 上传超时
  - 413 文件超过 8 MiB
  - 429 并发超过上限或触发限流
  - 500 服务内部错误
  - 503 服务繁忙
  - 504 识别超时
- 成功响应解析 `text`、`duration_ms`、`request_id`，并记录本次请求往返耗时 `Latency`。

### 4.5 daemon 状态机（`internal/daemon`）

状态：`idle`、`recording`、`pending`（达到最长时长自动停止）、`transcribing`。

| 命令 | 当前状态 | 行为 | 响应 |
|---|---|---|---|
| `start` | idle | 启动 pw-record；设置 `max_seconds` 定时器 | `{"ok":true,"state":"recording"}` |
| `start` | recording | 拒绝 | `{"ok":false,"state":"recording","error":"已经在录音中"}` |
| `start` | pending | 拒绝，提示先 stop | `{"ok":false,...}` |
| `start` | transcribing | 拒绝 | `{"ok":false,...}`（串行处理下基本不可达） |
| `stop` | recording | 停止采集 → transcribing → 电平检查 → ASR → 后处理 | 成功 `{"ok":true,"state":"idle","text":"...","latency_ms":...,"audio_ms":...}` |
| `stop` | pending | 取 pending PCM → transcribing → 同上 | 同上 |
| `stop` | idle/transcribing | 拒绝 | `{"ok":false,"state":...,"error":"当前没有在录音"}` |
| `cancel` | recording/pending | 终止录音并删除临时文件；状态回 idle | `{"ok":true,"state":"idle"}` |
| `status` / `ping` | 任意 | 查询 | `{"ok":true,"state":"..."}` |

`stop` 处理细节：

1. 持锁停止录音并切到 `transcribing`，释放锁后执行 ASR（避免长时间持锁）；
2. 计算电平与音频时长并记录日志；
3. 峰值 < 300 → 直接返回“未检测到声音，请检查麦克风是否静音”；
4. 调 ASR；失败时把 WAV 保存到 `failed_save_dir`（目录 0700、文件 0600，命名 `failed-YYYYmmdd-HHMMSS.wav`），返回 `识别失败：<原因>`；
5. 对原文 `TrimSpace` 并依次应用 `replacements`；结果为空返回“未识别到语音内容”；
6. 回到 `idle`，返回文本及耗时。

并发与关闭：

- Unix socket 监听队列上的连接在 `Serve()` 中**串行**处理；`cancel` 不会插队到正在执行的 `stop` 中；
- `Close()` 幂等：关闭 listener、停止定时器、Abort 当前录音、删除 socket 文件。

### 4.6 `arvoice-ctl`（`cmd/arvoice-ctl`）

终端调试工具，直接走同一 Unix socket 协议：

```bash
arvoice-ctl [--socket PATH] [--timeout 90s] [--raw] <start|stop|cancel|status|ping>
```

- `stop` 成功打印识别文本，并在 stderr 打印音频时长与请求耗时；
- 失败时打印 `错误（state=...）: ...` 并以非零退出。

### 4.7 Fcitx5 插件（`fcitx5-addon/src/arvoice.cpp`）

#### 4.7.1 注册与配置

- `fcitx5-addon/ardvoice.conf`：Addon 定义（addon 名 `ardvoice`），`Category=InputMethod`、`Library=libardvoice`、`OnDemand=True`、`Configurable=False`；
- `fcitx5-addon/inputmethod/arvoice.conf`：输入法条目 `Name[zh_CN]=ARD Voice IME`、`Addon=ardvoice`、`Icon=ard-voice-ime`（状态栏图标，移除原 `Label=语`）；
- 通过 `FCITX_ADDON_FACTORY(fcitx::VoiceEngineFactory)` 导出工厂符号；
- 插件在 `activate()`（切换输入法）时读取 `~/.config/arvoice-ime/config.json` 的 `toggle_hotkey`（路径可用 `ARVOICE_CONFIG` 覆盖，支持 `RightCtrl` 别名以及 Fcitx5 键名格式）；缺失或无效时回退到 `Right Ctrl`。
- 状态栏图标 `ard-voice-ime` 由 `resources/icons/hicolor/<size>/apps/ard-voice-ime.png` 提供（由 `resources/ARD-Logo.png` 缩放生成）。

#### 4.7.2 状态与生命周期

插件内部状态：`Idle`、`Starting`、`Recording`、`Stopping`，配合 `gen_`（generation 计数）与 `stateSince_`（进入状态的时间，用于防止热键/点击重复触发）。

| 回调 | 行为 |
|---|---|
| `activate` | 清除错误与旧定时器、`gen_++`、状态置 Idle、显示浮动状态栏（不自动录音） |
| `deactivate` | 取消当前请求/录音（必要时向 daemon 发 `cancel`）、清空面板、`ic_ = nullptr` |
| `reset` | 若正在录音/等待则发 `cancel`；状态回 Idle；保持状态栏可见 |
| `keyEvent` | 见 4.7.4 |
| 按钮点击（`VoiceButtonCandidate::select`） | 见 4.7.5 |

注意 fcitx5 生命周期：FocusOut 触发 `deactivate`，FocusIn 触发 `activate`，因此切走窗口状态栏隐藏、切回重新显示；`ResetEvent` 触发 `reset`，只复位状态不清空输入上下文。

#### 4.7.3 浮动状态栏与提示

`refreshPanel()` 每次先 `panel.reset()`，然后：

- 设置 `panel.setPreedit(Text)`（仅浮动面板显示的提示）；
- **不设置** `panel.setClientPreedit()`，**不调用** `ic_->updatePreedit()`，因此目标输入框中不会出现提示文字；
- 设置一个 `CommonCandidateList`（单候选、`CandidateLayoutHint::Horizontal`、`setGlobalCursorIndex(-1)` 取消高亮选中），其中唯一候选为自定义 `VoiceButtonCandidate`：
  - 重写 `setCustomLabel(Text{})` 隐藏序号标签；
  - 重写 `select(InputContext *)` 调用 `onButtonClick()`，从而支持鼠标点击和触控点击（classicui 的 X11 与 Wayland 输入窗口均通过 `candidate->select(inputContext)` 处理候选点击）；
- 调用 `ic_->updateUserInterface(UserInterfaceComponent::InputPanel)`。

各状态面板内容：

| 状态 | 按钮（候选）文本 | 浮动面板提示（preedit） |
|---|---|---|
| Idle | `🎤 语音输入（点击录音）` | 空；若有错误则显示错误（3 秒后清除） |
| Starting | `🎤 正在启动…` | `正在启动录音…` |
| Recording | `🔴 录音中…（点击结束）` | `录音中… <快捷键> 结束 / Esc 取消` |
| Stopping | `… 识别中…` | `识别中…` |

图标使用 Noto Color Emoji（本机已安装，🎤 U+1F3A4 / 🔴 U+1F534 均有字形）。

#### 4.7.4 键盘处理

- 释放事件（`isRelease()`）直接返回；
- `Recording`：
  - `toggle_hotkey`（默认 Right Ctrl / `Control_R`）：消费按键及释放事件；若距进入 Recording 已满 300 ms，则结束录音（防止连发导致立刻结束）；
  - Esc：消费按键，发 `cancel` 回 Idle；
  - 其他非修饰键：消费，避免录音期间误输入；
- `Starting` / `Stopping`：消费所有非修饰键；
- `Idle`：
  - `toggle_hotkey`：消费按键，开始录音；
  - 其他键不拦截，继续传给应用（用户临时输入普通字符仍可用）。

#### 4.7.5 按钮点击

| 当前状态 | 点击行为 |
|---|---|
| Idle | 清除错误/定时器、`gen_++`、开始录音 |
| Recording | 距进入 Recording ≥300 ms 时结束录音 |
| Starting / Stopping | 忽略 |

#### 4.7.6 非阻塞 socket 请求

- `sendRequest(cmd, timeoutMs, callback)`：同一时刻只保留一个请求；先关闭旧连接、重置状态；
- `socket(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC)`；
- 阶段机：`Connecting`（`EINPROGRESS`，用 `SO_ERROR` 判断结果）→ `Writing`（写 `{"cmd":"..."}\n`）→ `Reading`（读到换行或 EOF）；
- 通过 `EventLoop::addIOEvent(fd, {In, Out, Err, Hup}, ...)` 监听；一次性 `addTimeEvent` 做超时（start 5 s、stop 90 s、cancel 3 s）；
- 响应上限 64 KiB；解析失败/连接失败/超时都转成错误回调；
- 内置极简 JSON 解析器：支持字符串转义、`\uXXXX`（含代理对）与跳过任意嵌套值，仅提取 `ok`、`text`、`error`、`state`。

socket 路径解析顺序与 daemon 一致：`ARVOICE_SOCKET` > `$XDG_RUNTIME_DIR/arvoice-ime.sock` > `/tmp/arvoice-ime-<uid>.sock`。

#### 4.7.7 提交文本

`stop` 返回成功后：

1. 状态置 Idle，`refreshPanel()` 恢复 `🎤` 按钮；
2. 若 `ic_ == instance_->mostRecentInputContext()` 则调用 `ic_->commitString(text)`；否则（失焦竞态）丢弃并记录警告，不向错误窗口提交。

---

## 5. Socket 协议

- 地址：默认 `$XDG_RUNTIME_DIR/arvoice-ime.sock`（权限 0600）；
- 编码：UTF-8，一连接一请求一响应，行分隔 JSON；
- 插件请求示例：`{"cmd":"start"}\n`。

响应字段：

| 字段 | 类型 | 说明 |
|---|---|---|
| `ok` | bool | 是否成功 |
| `state` | string | 处理后的（或当前的）daemon 状态 |
| `text` | string | `stop` 成功时的识别文本 |
| `error` | string | 失败原因（`ok=false` 时） |
| `latency_ms` | int | 本次 ASR HTTP 请求耗时（ms） |
| `audio_ms` | int | 音频时长（ms） |

错误场景示例：

- `{"ok":false,"state":"idle","error":"未检测到声音，请检查麦克风是否静音"}`
- `{"ok":false,"state":"idle","error":"识别失败：HTTP 401（API Key 无效或未授权）：..."}`
- `{"ok":false,"state":"recording","error":"已经在录音中"}`

---

## 6. 安全与隐私

| 项目 | 措施 |
|---|---|
| API Key | 仅从环境变量或 0600 权限文件读取；不打印内容；不放进命令行参数（避免 `ps` 泄露） |
| 音频数据 | 会发送到 DeepSeek 云端；README 与配置中明确说明；不做本地留存（除失败时落盘） |
| 失败录音 | `failed_save_dir` 目录 0700、文件 0600 |
| 转写文本 | 不写入日志；只记录字符数与耗时 |
| daemon 通路 | Unix socket 权限 0600，仅当前用户可访问；若检测到已有实例在监听会拒绝重复启动 |
| 系统服务环境 | `~/.config/arvoice-ime/api_key` 为推荐方式（systemd user 服务不继承交互 shell 环境变量） |

---

## 7. 构建、安装与部署

### 7.1 构建（`scripts/build.sh`）

1. `CGO_ENABLED=0 go build -trimpath` 生成 `build/bin/arvoiced` 与 `build/bin/arvoice-ctl`；
2. Fcitx5 插件：
   - 若 `pkg-config --exists Fcitx5Core` 直接 CMake + Ninja 构建 `build/addon/libardvoice.so`（`-DCMAKE_SKIP_RPATH=ON`）；
   - 否则从 apt 下载 `libfcitx5core-dev`、`libfcitx5config-dev`、`libfcitx5utils-dev` 解压到 `build/fcitx5-devroot`（无需 sudo），为悬空的 `.so` 软链补上系统已安装的版本化库，设置 `PKG_CONFIG_SYSROOT_DIR` / `LIBRARY_PATH` 构建。
3. 产物链接系统 `libFcitx5Core.so.7`、`libFcitx5Config.so.6`、`libFcitx5Utils.so.2`，无临时 rpath。

依赖：Go、cmake、ninja（或 make）、g++、pkg-config、`pw-record`（pipewire-bin）、ffmpeg（仅 Phase 0 文件模式需要）。

### 7.2 安装（`scripts/install-user.sh`）

安装内容：

| 路径 | 内容 |
|---|---|
| `~/.local/bin/arvoiced`、`~/.local/bin/arvoice-ctl` | 可执行文件 |
| `~/.config/arvoice-ime/config.json` | 不存在时从 `packaging/config.example.json` 复制（0600） |
| `~/.local/share/fcitx5/addon/ardvoice.conf` | Addon 配置 |
| `~/.local/share/fcitx5/inputmethod/arvoice.conf` | 输入法条目 |
| `~/.local/share/icons/hicolor/*/apps/ard-voice-ime.png` | 状态栏图标 |
| `~/.local/lib/fcitx5/libardvoice.so`（默认）或系统 fcitx5 插件目录（`--system-lib`） | 插件动态库 |
| `~/.config/environment.d/arvoice.conf`（仅纯用户模式） | `FCITX_ADDON_DIRS=<用户目录>:<系统 fcitx5 插件目录>` |
| `~/.config/systemd/user/arvoiced.service` | systemd user 服务（`packaging/arvoiced.service`） |

- `--system-lib`：使用 `sudo` 把 `libardvoice.so` 装入系统插件目录（并清理旧版 `libarvoice.so`）（通过查找 `libpinyin.so` 所在目录自动定位，回退 `/usr/lib/<triplet>/fcitx5`），无需重新登录即可被 fcitx5 发现；
- 安装时会删除旧版 `~/.local/share/fcitx5/addon/arvoice.conf`（addon 已更名为 `ardvoice`），输入法条目文件名仍为 `arvoice.conf` 以兼容现有 fcitx5 profile；
- `--enable-service`：安装后执行 `systemctl --user daemon-reload && systemctl --user enable --now arvoiced.service`；
- 脚本不会自动创建 API Key 文件，也不会自动重启 fcitx5。

### 7.3 systemd user 服务

```ini
[Unit]
Description=ARVoiceIme daemon (DeepSeek ASR voice input)
After=pipewire.service graphical-session.target
PartOf=graphical-session.target

[Service]
Type=simple
ExecStart=%h/.local/bin/arvoiced
Restart=on-failure
RestartSec=2

[Install]
WantedBy=graphical-session.target
```

---

## 8. 测试

### 8.1 单元测试（`CGO_ENABLED=0 go test ./...`，共 13 项）

| 包 | 覆盖点 |
|---|---|
| `internal/asr` | WAV 头字段、成功请求（Header/Content-Type/体积）、503 重试、401 不重试、空/奇数长度/超 120s 拒绝 |
| `internal/config` | 默认值与文件覆盖、显式缺失文件报错、`max_seconds` 越界、API Key 优先级（CLI > env > file） |
| `internal/recorder` | 静音、正弦波 RMS/峰值/dBFS、削波计数 |
| `internal/daemon` | `replacements` 顺序替换、PCM 超长截断 |

### 8.2 本地端到端测试（无需真实 API Key）

方法：用临时 Python HTTP stub 作为 `api_url`，用伪造的 `pw-record`（固定输出 1 秒正弦/静音 PCM）替代真实麦克风，通过 `arvoice-ctl` 驱动。

已验证场景：

| 场景 | 预期 | 结果 |
|---|---|---|
| 正常 stop | 返回识别文本并应用 `去从 → 去重` | ✅ |
| stub 首次 503 | 重试一次后成功（logs attempts=2） | ✅ |
| stub 返回 HTTP 500 | 返回错误并把原始 WAV 保存到 `failed-*`（0600） | ✅ |
| 静音录音 | 返回“未检测到声音，请检查麦克风是否静音” | ✅ |
| `max_seconds=1` | 1 s 后自动进入 `pending`，`stop` 正常识别 | ✅ |
| `cancel` | 录音终止、临时文件清理、回到 idle | ✅ |
| 重复 start / 未录音 stop | 返回明确中文错误 | ✅ |
| 真实 `pw-record` 录音 | WAV multipart 上传成功（stub 校验 RIFF/WAVE 头） | ✅ |

### 8.3 实机验证状态

- daemon 已在本机真实 `pw-record` 下验证；
- `libardvoice.so` 已完成编译链接验证（导出 `fcitx_addon_factory_instance`、链接系统 fcitx5 库），**尚未加载进用户正在运行的 fcitx5 实机验证**；
- 安装脚本已在临时 `HOME` 下验证文件落盘与环境文件生成。

---

## 9. 已知限制与风险

| 限制/风险 | 影响 | 缓解 |
|---|---|---|
| ASR 非流式 | 松手/点击结束后才出字，等待约 0.8–2 s | 浮动面板显示“识别中…”；提示音/动画可后续补充 |
| 无热词/上下文参数 | 同音/领域术语错误（如 `去重 → 去从/驱虫`） | `replacements` 用户词典；注意是全局字面替换，可能误伤正常词 |
| 插件依赖 fcitx5 classicui 浮动面板 | 其他 UI 前端/主题下状态栏外观或点击可能异常 | README 说明；Ubuntu 默认 classicui |
| 目标应用兼容性 | 少数应用（部分游戏、旧 Electron、自绘 UI）不支持 IME 输入 | 受限于 fcitx5 本身的前端覆盖 |
| Emoji 图标 | 依赖系统 emoji 字体（Noto Color Emoji） | 本机已验证存在；缺失时可改用文字标签 |
| 识别期间失焦/切换输入法 | 结果被丢弃 | 不向错误窗口提交；失败录音不保存该场景 |
| 单用户单实例 | 同时只能处理一段录音 | 串行状态机，冲突请求返回中文错误 |
| 无离线降级 | 断网/接口不可用时不可用 | 失败时保存 WAV 可后续重试 |
| 失败 WAV 留存策略 | 不会自动清理 `~/.cache/arvoice-ime/failed/` | 后续可加数量/时间上限 |
| 插件 `replacements` 修改 | 需重启 daemon（`systemctl --user restart arvoiced`） | 无热加载 |
| 录音电平 | 过高削波、过低影响识别 | daemon 记录峰值/削波数；建议音量 0.2–0.35（按环境调节） |

---

## 10. 后续规划（Phase 2+）

1. **交互完善**：录音/识别失败提示音或状态图标动画；提交前候选预览与编辑（Enter 确认 / Esc 取消 / 方向键选择）；状态栏常驻与位置微调。
2. **识别质量**：用户词典支持拼音/上下文条件；可选 LLM 后处理（可开关，注意延迟与成本）；在 API 支持热词后接入。
3. **可靠性**：失败录音一键重试；网络恢复自动重试队列；HTTP keep-alive 长连接复用（daemon 已复用 Transport，后续可预热连接降低首包延迟）。
4. **音频链路**：可选使用 `--target` 指定输入设备；蓝牙耳麦采样率适配；自适应音量提示。
5. **分发与运维**：`.deb` 打包（含 systemd unit 与 fcitx5 插件配置）；自动安装脚本对 systemd 服务与环境变量的检查；日志轮转/失败文件清理。
6. **扩展**：全局快捷键/托盘图标（非 fcitx5 上下文时）；本地 ASR 降级；macOS/Windows 或 IBus 引擎。

---

## 11. 附录：文件清单

```
ARDVoiceIme/
├── README.md                        仓库总览
├── linux/                           Linux 版本
│   ├── README.md                    使用说明
│   ├── go.mod
│   ├── cmd/
│   │   ├── arvoiced/main.go         常驻服务入口
│   │   └── arvoice-ctl/main.go      终端调试工具
│   ├── internal/
│   │   ├── config/config.go (+_test.go) 配置与 Key 加载
│   │   ├── recorder/recorder.go (+_test.go) pw-record 采集与电平分析
│   │   ├── asr/client.go (+_test.go)    DeepSeek ASR 客户端
│   │   └── daemon/daemon.go (+_test.go) 状态机与 Unix socket 服务
│   ├── fcitx5-addon/
│   │   ├── CMakeLists.txt
│   │   ├── ardvoice.conf            Fcitx5 Addon 配置
│   │   ├── inputmethod/arvoice.conf 输入法条目
│   │   └── src/arvoice.cpp          Fcitx5 引擎插件
│   ├── resources/
│   │   ├── ARD-Logo.png             原始 Logo
│   │   └── icons/hicolor/<size>/apps/ard-voice-ime.png  状态栏图标（多种尺寸）
│   ├── packaging/
│   │   ├── arvoiced.service         systemd user 服务模板
│   │   └── config.example.json      配置模板
│   ├── scripts/
│   │   ├── build.sh                 构建脚本
│   │   ├── install-user.sh          用户目录安装脚本
│   │   └── phase0_probe.py          Phase 0 探测脚本
│   └── doc/
│       └── design.md                本文档
└── windows/                         Windows 版本（开发中）
```

Phase 0 探测产物默认位于 `~/.cache/arvoice-probe/<时间戳>/`，不属于仓库内容。
