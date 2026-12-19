/*
 * ARVoiceIme Fcitx5 输入法引擎插件。
 *
 * 与 arvoiced（Go daemon）通过 Unix socket 上的行分隔 JSON 协议通信：
 *   {"cmd":"start"}  -> {"ok":true,"state":"recording"}
 *   {"cmd":"stop"}   -> {"ok":true,"text":"...","state":"idle"}（等待识别完成）
 *   {"cmd":"cancel"} -> {"ok":true,"state":"idle"}
 * 所有网络等待都通过 fcitx5 EventLoop 的非阻塞 IO 完成，不阻塞输入法主循环。
 *
 * 交互：
 *   - 切换到本输入法后，在光标处显示浮动状态栏（🎤 语音输入（点击录音））；
 *   - 点击状态栏按钮或按配置的快捷键（默认 Right Ctrl）开始录音，按钮变为
 *     🔴 录音中…（点击/再按快捷键结束）；
 *   - 录音中按 Esc 取消；提交后恢复 🎤 按钮，可再次点击或按快捷键开始下一段；
 *   - 状态提示只显示在浮动面板中，不设置 clientPreedit，不污染目标输入区域；
 *   - 失焦/切换输入法时自动取消。
 */

#include <fcitx/addonfactory.h>
#include <fcitx/addoninstance.h>
#include <fcitx/addonmanager.h>
#include <fcitx/candidatelist.h>
#include <fcitx/event.h>
#include <fcitx/inputcontext.h>
#include <fcitx/inputmethodengine.h>
#include <fcitx/inputpanel.h>
#include <fcitx/instance.h>
#include <fcitx/text.h>
#include <fcitx-utils/event.h>
#include <fcitx-utils/keysym.h>
#include <fcitx-utils/log.h>

#include <cctype>
#include <chrono>
#include <cstring>
#include <errno.h>
#include <fcntl.h>
#include <fstream>
#include <functional>
#include <iterator>
#include <memory>
#include <string>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

namespace {

std::string socketPath() {
    if (const char *env = getenv("ARVOICE_SOCKET"); env && *env) {
        return env;
    }
    if (const char *rt = getenv("XDG_RUNTIME_DIR"); rt && *rt) {
        return std::string(rt) + "/arvoice-ime.sock";
    }
    return "/tmp/arvoice-ime-" + std::to_string(getuid()) + ".sock";
}

// 配置文件路径：ARVOICE_CONFIG > $XDG_CONFIG_HOME/arvoice-ime/config.json
// > ~/.config/arvoice-ime/config.json（与 daemon 共用同一份 config.json）。
std::string configPath() {
    if (const char *env = getenv("ARVOICE_CONFIG"); env && *env) {
        return env;
    }
    if (const char *xdg = getenv("XDG_CONFIG_HOME"); xdg && *xdg) {
        return std::string(xdg) + "/arvoice-ime/config.json";
    }
    if (const char *home = getenv("HOME"); home && *home) {
        return std::string(home) + "/.config/arvoice-ime/config.json";
    }
    return "";
}

// ----------------------------- 极简 JSON 解析 -----------------------------

void skipWs(const std::string &s, size_t &i) {
    while (i < s.size() &&
           (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n')) {
        ++i;
    }
}

bool parseHex4(const std::string &s, size_t &i, unsigned &out) {
    if (i + 4 > s.size()) {
        return false;
    }
    unsigned v = 0;
    for (int k = 0; k < 4; ++k) {
        char c = s[i++];
        v <<= 4;
        if (c >= '0' && c <= '9') {
            v |= static_cast<unsigned>(c - '0');
        } else if (c >= 'a' && c <= 'f') {
            v |= static_cast<unsigned>(c - 'a' + 10);
        } else if (c >= 'A' && c <= 'F') {
            v |= static_cast<unsigned>(c - 'A' + 10);
        } else {
            return false;
        }
    }
    out = v;
    return true;
}

void appendUtf8(std::string &out, unsigned cp) {
    if (cp <= 0x7F) {
        out.push_back(static_cast<char>(cp));
    } else if (cp <= 0x7FF) {
        out.push_back(static_cast<char>(0xC0 | (cp >> 6)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    } else if (cp <= 0xFFFF) {
        out.push_back(static_cast<char>(0xE0 | (cp >> 12)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    } else {
        out.push_back(static_cast<char>(0xF0 | (cp >> 18)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 12) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
        out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
    }
}

bool parseJsonString(const std::string &s, size_t &i, std::string &out) {
    if (i >= s.size() || s[i] != '"') {
        return false;
    }
    ++i;
    out.clear();
    while (i < s.size()) {
        unsigned char c = static_cast<unsigned char>(s[i++]);
        if (c == '"') {
            return true;
        }
        if (c != '\\') {
            out.push_back(static_cast<char>(c));
            continue;
        }
        if (i >= s.size()) {
            return false;
        }
        char e = s[i++];
        switch (e) {
        case '"': out.push_back('"'); break;
        case '\\': out.push_back('\\'); break;
        case '/': out.push_back('/'); break;
        case 'b': out.push_back('\b'); break;
        case 'f': out.push_back('\f'); break;
        case 'n': out.push_back('\n'); break;
        case 'r': out.push_back('\r'); break;
        case 't': out.push_back('\t'); break;
        case 'u': {
            unsigned cp = 0;
            if (!parseHex4(s, i, cp)) {
                return false;
            }
            if (cp >= 0xD800 && cp <= 0xDBFF && i + 6 <= s.size() &&
                s[i] == '\\' && s[i + 1] == 'u') {
                size_t save = i;
                i += 2;
                unsigned lo = 0;
                if (parseHex4(s, i, lo) && lo >= 0xDC00 && lo <= 0xDFFF) {
                    cp = 0x10000 + ((cp - 0xD800) << 10) + (lo - 0xDC00);
                } else {
                    i = save;
                }
            }
            appendUtf8(out, cp);
            break;
        }
        default:
            return false;
        }
    }
    return false;
}

void skipJsonValue(const std::string &s, size_t &i) {
    skipWs(s, i);
    if (i >= s.size()) {
        return;
    }
    if (s[i] == '"') {
        std::string tmp;
        parseJsonString(s, i, tmp);
        return;
    }
    if (s[i] == '{' || s[i] == '[') {
        char open = s[i];
        char close = (open == '{') ? '}' : ']';
        int depth = 0;
        bool inStr = false;
        while (i < s.size()) {
            char ch = s[i++];
            if (inStr) {
                if (ch == '\\' && i < s.size()) {
                    ++i;
                } else if (ch == '"') {
                    inStr = false;
                }
                continue;
            }
            if (ch == '"') {
                inStr = true;
            } else if (ch == open) {
                ++depth;
            } else if (ch == close) {
                if (--depth == 0) {
                    return;
                }
            }
        }
        return;
    }
    while (i < s.size() && s[i] != ',' && s[i] != '}' && s[i] != ']' &&
           s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n') {
        ++i;
    }
}

struct ParsedResponse {
    bool ok = false;
    bool hasOk = false;
    std::string text;
    std::string error;
    std::string state;
};

ParsedResponse parseResponse(const std::string &line) {
    ParsedResponse r;
    size_t i = 0;
    skipWs(line, i);
    if (i >= line.size() || line[i] != '{') {
        return r;
    }
    ++i;
    while (i < line.size()) {
        skipWs(line, i);
        if (i < line.size() && line[i] == '}') {
            break;
        }
        std::string key;
        if (!parseJsonString(line, i, key)) {
            break;
        }
        skipWs(line, i);
        if (i >= line.size() || line[i] != ':') {
            break;
        }
        ++i;
        skipWs(line, i);
        if (i >= line.size()) {
            break;
        }
        if (key == "ok" && line.compare(i, 4, "true") == 0) {
            r.hasOk = true;
            r.ok = true;
            i += 4;
        } else if (key == "ok" && line.compare(i, 5, "false") == 0) {
            r.hasOk = true;
            r.ok = false;
            i += 5;
        } else if (key == "text" || key == "error" || key == "state") {
            std::string val;
            if (!parseJsonString(line, i, val)) {
                skipJsonValue(line, i);
                val.clear();
            }
            if (key == "text") {
                r.text = val;
            } else if (key == "error") {
                r.error = val;
            } else {
                r.state = val;
            }
        } else {
            skipJsonValue(line, i);
        }
        skipWs(line, i);
        if (i < line.size() && line[i] == ',') {
            ++i;
            continue;
        }
        if (i < line.size() && line[i] == '}') {
            break;
        }
        break;
    }
    return r;
}

// 从 JSON 顶层对象中读取字符串字段（仅用于 config.json 的简单配置）。
bool parseTopLevelString(const std::string &json, const std::string &wantKey,
                         std::string &out) {
    size_t i = 0;
    skipWs(json, i);
    if (i >= json.size() || json[i] != '{') {
        return false;
    }
    ++i;
    bool found = false;
    while (i < json.size()) {
        skipWs(json, i);
        if (i >= json.size() || json[i] == '}') {
            break;
        }
        std::string key;
        if (!parseJsonString(json, i, key)) {
            break;
        }
        skipWs(json, i);
        if (i >= json.size() || json[i] != ':') {
            break;
        }
        ++i;
        skipWs(json, i);
        if (key == wantKey && i < json.size() && json[i] == '"') {
            std::string val;
            if (parseJsonString(json, i, val)) {
                out = val;
                found = true;
            }
        } else {
            skipJsonValue(json, i);
        }
        skipWs(json, i);
        if (i < json.size() && json[i] == ',') {
            ++i;
            continue;
        }
        break;
    }
    return found;
}

std::string trimAscii(const std::string &s) {
    size_t b = 0;
    size_t e = s.size();
    while (b < e && std::isspace(static_cast<unsigned char>(s[b]))) {
        ++b;
    }
    while (e > b && std::isspace(static_cast<unsigned char>(s[e - 1]))) {
        --e;
    }
    return s.substr(b, e - b);
}

// 读取 config.json 中的 toggle_hotkey（文件不存在/字段缺失/解析失败时返回空）。
std::string readConfigToggleHotkey() {
    const std::string path = configPath();
    if (path.empty()) {
        return "";
    }
    std::ifstream in(path);
    if (!in) {
        return "";
    }
    std::string content((std::istreambuf_iterator<char>(in)),
                        std::istreambuf_iterator<char>());
    std::string val;
    if (!parseTopLevelString(content, "toggle_hotkey", val)) {
        return "";
    }
    return trimAscii(val);
}

} // namespace

namespace fcitx {

// 浮动状态栏中的可点击按钮：点击时触发回调（开始/结束录音）。
class VoiceButtonCandidate final : public CandidateWord {
public:
    VoiceButtonCandidate(Text text, std::function<void()> onSelect)
        : CandidateWord(std::move(text)), onSelect_(std::move(onSelect)) {
        setCustomLabel(Text{});
    }
    void select(InputContext *) const override {
        if (onSelect_) {
            onSelect_();
        }
    }

private:
    std::function<void()> onSelect_;
};

class VoiceEngine final : public InputMethodEngineV2 {
public:
    explicit VoiceEngine(Instance *instance) : instance_(instance) {}
    ~VoiceEngine() override {
        if (errorTimer_) {
            errorTimer_.reset();
        }
        closeSocket();
    }

    void activate(const InputMethodEntry &, InputContextEvent &event) override {
        if (ic_ && ic_ != event.inputContext()) {
            cleanup(ic_);
        }
        ic_ = event.inputContext();
        if (errorTimer_) {
            errorTimer_.reset();
        }
        errorText_.clear();
        toggleKeyDown_ = false;
        reloadToggleKey();
        ++gen_;
        setState(State::Idle);
        // 切换到本输入法时只显示状态栏（麦克风按钮），不自动开始录音。
        refreshPanel();
    }

    void deactivate(const InputMethodEntry &, InputContextEvent &event) override {
        cleanup(event.inputContext());
    }

    void reset(const InputMethodEntry &, InputContextEvent &event) override {
        auto *ic = event.inputContext();
        if (ic_ && ic_ != ic) {
            cleanup(ic_);
        }
        ic_ = ic;
        const bool active = (state_ == State::Starting ||
                             state_ == State::Recording ||
                             state_ == State::Stopping);
        ++gen_;
        setState(State::Idle);
        errorText_.clear();
        toggleKeyDown_ = false;
        if (errorTimer_) {
            errorTimer_.reset();
        }
        if (active) {
            sendRequest("cancel", 3000,
                        [](bool, const std::string &, const std::string &) {});
        } else {
            callback_ = nullptr;
            closeSocket();
        }
        // 复位后仍保持状态栏可见。
        refreshPanel();
    }

    void keyEvent(const InputMethodEntry &, KeyEvent &keyEvent) override {
        if (!ic_ || keyEvent.inputContext() != ic_) {
            return;
        }
        if (keyEvent.isRelease()) {
            // 消费快捷键的释放事件，避免应用收到无配对的 release。
            if (matchesToggleKey(keyEvent) || toggleKeyDown_) {
                toggleKeyDown_ = false;
                keyEvent.filterAndAccept();
            }
            return;
        }

        if (matchesToggleKey(keyEvent)) {
            keyEvent.filterAndAccept();
            // 长按产生的重复按下事件只处理一次。
            if (!toggleKeyDown_) {
                toggleKeyDown_ = true;
                onButtonClick();
            }
            return;
        }

        const Key key = keyEvent.key();
        const KeySym sym = key.sym();
        switch (state_) {
        case State::Recording:
            if (sym == FcitxKey_Escape) {
                keyEvent.filterAndAccept();
                cancelToIdle();
                return;
            }
            if (!key.isModifier()) {
                keyEvent.filterAndAccept();
            }
            return;
        case State::Starting:
        case State::Stopping:
            if (!key.isModifier()) {
                keyEvent.filterAndAccept();
            }
            return;
        case State::Idle:
            return;
        }
    }

private:
    enum class State { Idle, Starting, Recording, Stopping };
    enum class SockPhase { None, Connecting, Writing, Reading };
    using Callback =
        std::function<void(bool ok, const std::string &text,
                           const std::string &error)>;

    Instance *instance_;
    InputContext *ic_ = nullptr;
    State state_ = State::Idle;
    std::chrono::steady_clock::time_point stateSince_ =
        std::chrono::steady_clock::now();
    uint64_t gen_ = 0;

    // socket 请求状态（同一时刻只允许一个进行中的请求）
    int fd_ = -1;
    SockPhase phase_ = SockPhase::None;
    std::string outBuf_;
    size_t outSent_ = 0;
    std::string inBuf_;
    Callback callback_;
    std::unique_ptr<EventSourceIO> io_;
    std::unique_ptr<EventSourceTime> timeout_;
    std::unique_ptr<EventSourceTime> errorTimer_;
    std::string errorText_;

    // 开始/结束录音的快捷键，来自 ~/.config/arvoice-ime/config.json 的
    // toggle_hotkey（默认 Right Ctrl / Control_R）。
    Key toggleKey_{FcitxKey_Control_R};
    std::string toggleKeyLabel_ = "Right Ctrl";
    bool toggleKeyDown_ = false;

    static Key parseToggleKey(const std::string &raw, std::string *label) {
        std::string compact;
        for (char c : raw) {
            if (c == ' ' || c == '\t' || c == '_' || c == '-') {
                continue;
            }
            compact.push_back(static_cast<char>(
                std::tolower(static_cast<unsigned char>(c))));
        }
        if (compact == "rightctrl" || compact == "rightcontrol" ||
            compact == "rctrl") {
            if (label) {
                *label = "Right Ctrl";
            }
            return Key(FcitxKey_Control_R);
        }
        if (compact == "leftctrl" || compact == "leftcontrol" ||
            compact == "lctrl") {
            if (label) {
                *label = "Left Ctrl";
            }
            return Key(FcitxKey_Control_L);
        }
        if (compact == "rightalt" || compact == "ralt") {
            if (label) {
                *label = "Right Alt";
            }
            return Key(FcitxKey_Alt_R);
        }
        if (compact == "leftalt" || compact == "lalt") {
            if (label) {
                *label = "Left Alt";
            }
            return Key(FcitxKey_Alt_L);
        }
        if (compact == "capslock") {
            if (label) {
                *label = "Caps Lock";
            }
            return Key(FcitxKey_Caps_Lock);
        }
        Key key(raw);
        if (!key.isValid()) {
            return Key();
        }
        key = key.normalize();
        if (label) {
            *label = raw;
        }
        return key;
    }

    void reloadToggleKey() {
        const std::string raw = readConfigToggleHotkey();
        if (raw.empty()) {
            toggleKey_ = Key(FcitxKey_Control_R);
            toggleKeyLabel_ = "Right Ctrl";
            return;
        }
        std::string label;
        Key parsed = parseToggleKey(raw, &label);
        if (!parsed.isValid()) {
            FCITX_WARN() << "ardvoice: 无效的 toggle_hotkey: " << raw
                         << "，回退为 Right Ctrl";
            toggleKey_ = Key(FcitxKey_Control_R);
            toggleKeyLabel_ = "Right Ctrl";
            return;
        }
        toggleKey_ = parsed;
        toggleKeyLabel_ = label.empty() ? raw : label;
    }

    bool matchesToggleKey(const KeyEvent &keyEvent) const {
        if (!toggleKey_.isValid()) {
            return false;
        }
        const Key key = keyEvent.key().normalize();
        if (key.sym() != toggleKey_.sym()) {
            return false;
        }
        if (toggleKey_.states() != KeyStates()) {
            return key.states() == toggleKey_.states();
        }
        // 修饰键作为快捷键时，部分前端会在事件里带上该修饰键自身的
        // state（如 Control_R 带 Ctrl），因此忽略其自身产生的 modifier。
        return Key::keySymToStates(toggleKey_.sym()) != KeyStates() ||
               key.states() == KeyStates();
    }

    void setState(State s) {
        state_ = s;
        stateSince_ = std::chrono::steady_clock::now();
    }

    // 刷新光标处浮动面板：
    //   - 候选按钮（麦克风 / 录音中图标，可点击开始/结束录音）
    //   - 状态提示只放在面板 preedit 中
    // 注意：不设置 clientPreedit、不调用 updatePreedit()，因此提示不会出现在
    // 待输入的目标区域里。
    void refreshPanel() {
        if (!ic_) {
            return;
        }
        auto &panel = ic_->inputPanel();
        panel.reset();

        std::string buttonText;
        std::string hint;
        switch (state_) {
        case State::Idle:
            buttonText = "🎤 语音输入（点击录音）";
            hint = errorText_;
            break;
        case State::Starting:
            buttonText = "🎤 正在启动…";
            hint = "正在启动录音…";
            break;
        case State::Recording:
            buttonText = "🔴 录音中…（点击结束）";
            hint = "录音中… " + toggleKeyLabel_ + " 结束 / Esc 取消";
            break;
        case State::Stopping:
            buttonText = "… 识别中…";
            hint = "识别中…";
            break;
        }
        if (!hint.empty()) {
            Text pre;
            pre.append(hint);
            panel.setPreedit(pre);
        }
        auto list = std::make_unique<CommonCandidateList>();
        list->setPageSize(1);
        list->setLayoutHint(CandidateLayoutHint::Horizontal);
        list->setGlobalCursorIndex(-1);
        Text btn;
        btn.append(buttonText);
        list->append(std::make_unique<VoiceButtonCandidate>(
            btn, [this]() { onButtonClick(); }));
        panel.setCandidateList(std::move(list));
        ic_->updateUserInterface(UserInterfaceComponent::InputPanel);
    }

    void onButtonClick() {
        switch (state_) {
        case State::Idle:
            if (errorTimer_) {
                errorTimer_.reset();
            }
            errorText_.clear();
            ++gen_;
            startRecording(gen_);
            break;
        case State::Recording: {
            auto elapsed = std::chrono::steady_clock::now() - stateSince_;
            if (elapsed >= std::chrono::milliseconds(300)) {
                stopRecording();
            }
            break;
        }
        case State::Starting:
        case State::Stopping:
            break;
        }
    }

    void showError(const std::string &msg) {
        errorText_ = "语音输入：" + msg;
        refreshPanel();
        if (errorTimer_) {
            errorTimer_.reset();
        }
        errorTimer_ = instance_->eventLoop().addTimeEvent(
            CLOCK_MONOTONIC, now(CLOCK_MONOTONIC) + 3000000ULL, 0,
            [this](EventSourceTime *, uint64_t) {
                if (state_ == State::Idle) {
                    errorText_.clear();
                    refreshPanel();
                }
                return false; // 一次性定时器，返回 false 移除
            });
    }

    void startRecording(uint64_t gen) {
        errorText_.clear();
        setState(State::Starting);
        refreshPanel();
        sendRequest("start", 5000, [this, gen](bool ok, const std::string &,
                                               const std::string &err) {
            if (gen != gen_) {
                return;
            }
            if (!ok) {
                setState(State::Idle);
                showError("启动录音失败：" + err);
                return;
            }
            setState(State::Recording);
            refreshPanel();
        });
    }

    void stopRecording() {
        errorText_.clear();
        setState(State::Stopping);
        refreshPanel();
        const uint64_t gen = gen_;
        sendRequest("stop", 90000, [this, gen](bool ok, const std::string &text,
                                               const std::string &err) {
            if (gen != gen_) {
                return;
            }
            setState(State::Idle);
            if (!ok) {
                showError(err);
                return;
            }
            if (!ic_) {
                return;
            }
            refreshPanel();
            if (ic_ == instance_->mostRecentInputContext()) {
                ic_->commitString(text);
            } else {
                FCITX_WARN()
                    << "ardvoice: focus changed before commit, result dropped";
            }
        });
    }

    void cancelToIdle() {
        ++gen_;
        setState(State::Idle);
        errorText_.clear();
        refreshPanel();
        sendRequest("cancel", 3000,
                    [](bool, const std::string &, const std::string &) {});
    }

    void cleanup(InputContext *ic) {
        const bool active = (state_ == State::Starting ||
                             state_ == State::Recording ||
                             state_ == State::Stopping);
        ++gen_;
        setState(State::Idle);
        errorText_.clear();
        toggleKeyDown_ = false;
        if (errorTimer_) {
            errorTimer_.reset();
        }
        if (active) {
            // 让 daemon 停止/取消当前录音。即使上一条连接还没写完，
            // abort 该连接后 cancel 也不会误伤后续 start（见 README）。
            sendRequest("cancel", 3000,
                        [](bool, const std::string &, const std::string &) {});
        } else {
            callback_ = nullptr;
            closeSocket();
        }
        if (ic) {
            auto &panel = ic->inputPanel();
            panel.reset();
            ic->updateUserInterface(UserInterfaceComponent::InputPanel);
        }
        if (ic_ == ic) {
            ic_ = nullptr;
        }
    }

    // ------------------------- 非阻塞 Unix socket -------------------------

    void closeSocket() {
        if (io_) {
            io_.reset();
        }
        if (timeout_) {
            timeout_.reset();
        }
        if (fd_ >= 0) {
            ::close(fd_);
            fd_ = -1;
        }
        phase_ = SockPhase::None;
        outBuf_.clear();
        outSent_ = 0;
        inBuf_.clear();
    }

    void finishRequest(bool ok, const std::string &text,
                       const std::string &error) {
        Callback cb = std::move(callback_);
        callback_ = nullptr;
        closeSocket();
        if (cb) {
            cb(ok, text, error);
        }
    }

    void sendRequest(const std::string &cmd, int timeoutMs, Callback cb) {
        closeSocket();
        callback_ = std::move(cb);
        outBuf_ = "{\"cmd\":\"" + cmd + "\"}\n";
        outSent_ = 0;
        inBuf_.clear();

        const std::string path = socketPath();
        sockaddr_un addr{};
        if (path.size() >= sizeof(addr.sun_path)) {
            finishRequest(false, "", "socket 路径过长");
            return;
        }
        int fd = ::socket(AF_UNIX, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
        if (fd < 0) {
            finishRequest(false, "",
                          std::string("创建 socket 失败: ") + strerror(errno));
            return;
        }
        addr.sun_family = AF_UNIX;
        memcpy(addr.sun_path, path.c_str(), path.size() + 1);
        const int rc =
            ::connect(fd, reinterpret_cast<sockaddr *>(&addr), sizeof(addr));
        fd_ = fd;
        if (rc == 0) {
            phase_ = SockPhase::Writing;
        } else if (errno == EINPROGRESS) {
            phase_ = SockPhase::Connecting;
        } else {
            const int e = errno;
            finishRequest(false, "",
                          std::string("连接 daemon 失败: ") + strerror(e));
            return;
        }

        io_ = instance_->eventLoop().addIOEvent(
            fd_,
            IOEventFlags{IOEventFlag::In, IOEventFlag::Out, IOEventFlag::Err,
                         IOEventFlag::Hup},
            [this](EventSourceIO *, int, IOEventFlags flags) {
                return onIO(flags);
            });
        timeout_ = instance_->eventLoop().addTimeEvent(
            CLOCK_MONOTONIC,
            now(CLOCK_MONOTONIC) + static_cast<uint64_t>(timeoutMs) * 1000, 0,
            [this](EventSourceTime *, uint64_t) {
                finishRequest(false, "", "等待 daemon 超时");
                return false;
            });
        if (phase_ == SockPhase::Writing) {
            doWrite();
        }
    }

    bool onIO(IOEventFlags flags) {
        if (phase_ == SockPhase::None) {
            return false;
        }
        if (phase_ == SockPhase::Connecting) {
            int err = 0;
            socklen_t len = sizeof(err);
            if (getsockopt(fd_, SOL_SOCKET, SO_ERROR, &err, &len) < 0) {
                err = errno;
            }
            if (err != 0) {
                finishRequest(false, "",
                              std::string("连接 daemon 失败: ") + strerror(err));
                return false;
            }
            phase_ = SockPhase::Writing;
        }
        (void)flags;
        if (phase_ == SockPhase::Writing) {
            if (!doWrite()) {
                return false;
            }
        }
        if (phase_ == SockPhase::Reading) {
            if (!doRead()) {
                return false;
            }
        }
        return phase_ != SockPhase::None;
    }

    bool doWrite() {
        while (outSent_ < outBuf_.size()) {
            ssize_t n = ::write(fd_, outBuf_.data() + outSent_,
                                outBuf_.size() - outSent_);
            if (n > 0) {
                outSent_ += static_cast<size_t>(n);
                continue;
            }
            if (n < 0 && (errno == EAGAIN || errno == EWOULDBLOCK ||
                          errno == EINTR)) {
                return true;
            }
            finishRequest(false, "",
                          std::string("发送请求失败: ") + strerror(errno));
            return false;
        }
        phase_ = SockPhase::Reading;
        return true;
    }

    bool doRead() {
        char buf[4096];
        for (;;) {
            ssize_t n = ::read(fd_, buf, sizeof(buf));
            if (n > 0) {
                inBuf_.append(buf, static_cast<size_t>(n));
                if (inBuf_.find('\n') != std::string::npos) {
                    completeResponse();
                    return false;
                }
                if (inBuf_.size() > 64 * 1024) {
                    finishRequest(false, "", "daemon 响应过长");
                    return false;
                }
                continue;
            }
            if (n == 0) {
                if (!inBuf_.empty()) {
                    completeResponse();
                } else {
                    finishRequest(false, "", "daemon 未返回内容");
                }
                return false;
            }
            if (errno == EINTR) {
                continue;
            }
            if (errno == EAGAIN || errno == EWOULDBLOCK) {
                return true;
            }
            finishRequest(false, "",
                          std::string("读取响应失败: ") + strerror(errno));
            return false;
        }
    }

    void completeResponse() {
        ParsedResponse r = parseResponse(inBuf_);
        if (!r.hasOk) {
            finishRequest(false, "", "无法解析 daemon 响应");
            return;
        }
        if (r.ok) {
            finishRequest(true, r.text, "");
        } else {
            finishRequest(false, "",
                          r.error.empty() ? "daemon 返回未知错误" : r.error);
        }
    }
};

class VoiceEngineFactory final : public AddonFactory {
public:
    AddonInstance *create(AddonManager *manager) override {
        return new VoiceEngine(manager->instance());
    }
};

} // namespace fcitx

FCITX_ADDON_FACTORY(fcitx::VoiceEngineFactory)
