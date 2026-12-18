// Package daemon 实现 ARVoiceIme 常驻服务：Unix socket 上的状态机 + 录音 + ASR。
package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"arvoice-ime/internal/asr"
	"arvoice-ime/internal/config"
	"arvoice-ime/internal/recorder"
)

const (
	StateIdle         = "idle"
	StateRecording    = "recording"
	StatePending      = "pending" // 达到最长时长自动停止，等待客户端发 stop
	StateTranscribing = "transcribing"

	silencePeakThreshold = 300 // 约 -40 dBFS，低于此值视为没有有效语音
)

// Request 是 socket 上的一行 JSON 请求。
type Request struct {
	Cmd string `json:"cmd"`
}

// Response 是 socket 上返回的一行 JSON 响应。
type Response struct {
	OK        bool   `json:"ok"`
	State     string `json:"state,omitempty"`
	Text      string `json:"text,omitempty"`
	Error     string `json:"error,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	AudioMS   int64  `json:"audio_ms,omitempty"`
}

// Daemon 是 ARVoiceIme 的核心服务。
type Daemon struct {
	cfg    config.Config
	client *asr.Client
	logger *log.Logger

	ln        net.Listener
	closed    chan struct{}
	closeOnce sync.Once

	mu         sync.Mutex
	state      string
	rec        *recorder.Recorder
	autoTimer  *time.Timer
	pendingPCM []byte
}

// New 创建服务实例。
func New(cfg config.Config, client *asr.Client, logger *log.Logger) *Daemon {
	if logger == nil {
		logger = log.Default()
	}
	return &Daemon{
		cfg:    cfg,
		client: client,
		logger: logger,
		state:  StateIdle,
		closed: make(chan struct{}),
	}
}

// Listen 创建并监听 Unix socket。
func (d *Daemon) Listen() error {
	sock := d.cfg.Socket
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		return fmt.Errorf("创建 socket 目录失败: %w", err)
	}
	// 清理残留 socket 文件。
	if fi, err := os.Stat(sock); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("socket 路径 %s 已存在且不是 socket 文件", sock)
		}
		if c, err := net.DialTimeout("unix", sock, 200*time.Millisecond); err == nil {
			c.Close()
			return fmt.Errorf("已有另一个 arvoiced 在监听 %s", sock)
		}
		os.Remove(sock)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("监听 %s 失败: %w", sock, err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		ln.Close()
		return fmt.Errorf("设置 socket 权限失败: %w", err)
	}
	d.ln = ln
	return nil
}

// Serve 串行处理连接（保证 start/stop/cancel 的顺序），阻塞直到 Close 被调用。
func (d *Daemon) Serve() error {
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			select {
			case <-d.closed:
				return nil
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			// 临时错误，短暂等待后继续。
			d.logger.Printf("accept 错误: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		d.handleConn(conn)
	}
}

// Close 停止监听并清理正在进行的录音。
func (d *Daemon) Close() {
	d.closeOnce.Do(func() {
		close(d.closed)
		if d.ln != nil {
			d.ln.Close()
		}
		d.mu.Lock()
		if d.autoTimer != nil {
			d.autoTimer.Stop()
			d.autoTimer = nil
		}
		if d.rec != nil {
			d.rec.Abort()
			d.rec = nil
		}
		d.pendingPCM = nil
		d.state = StateIdle
		d.mu.Unlock()
		os.Remove(d.cfg.Socket)
	})
}

func (d *Daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return
	}
	var req Request
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &req); err != nil {
		d.writeResp(conn, Response{OK: false, Error: "请求不是合法 JSON"})
		return
	}
	var resp Response
	switch strings.TrimSpace(req.Cmd) {
	case "start":
		resp = d.handleStart()
	case "stop":
		resp = d.handleStop()
	case "cancel":
		resp = d.handleCancel()
	case "status", "ping":
		d.mu.Lock()
		resp = Response{OK: true, State: d.state}
		d.mu.Unlock()
	default:
		resp = Response{OK: false, Error: fmt.Sprintf("未知命令: %q", req.Cmd)}
	}
	d.mu.Lock()
	if resp.State == "" {
		resp.State = d.state
	}
	d.mu.Unlock()
	d.writeResp(conn, resp)
}

func (d *Daemon) writeResp(conn net.Conn, resp Response) {
	_ = conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
	_ = json.NewEncoder(conn).Encode(resp)
}

func (d *Daemon) handleStart() Response {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch d.state {
	case StateRecording:
		return Response{OK: false, State: d.state, Error: "已经在录音中"}
	case StatePending:
		return Response{OK: false, State: d.state, Error: "已有待识别的录音，请先发送 stop"}
	case StateTranscribing:
		return Response{OK: false, State: d.state, Error: "正在识别上一段，请稍候"}
	}
	rec, err := recorder.Start()
	if err != nil {
		d.state = StateIdle
		d.logger.Printf("启动录音失败: %v", err)
		return Response{OK: false, State: StateIdle, Error: err.Error()}
	}
	d.rec = rec
	d.state = StateRecording
	d.pendingPCM = nil
	maxDur := time.Duration(d.cfg.MaxSeconds) * time.Second
	d.autoTimer = time.AfterFunc(maxDur, d.onAutoStop)
	d.logger.Printf("开始录音（上限 %d 秒）", d.cfg.MaxSeconds)
	return Response{OK: true, State: StateRecording}
}

// onAutoStop 在录音达到接口上限时自动停止并进入 pending 状态。
func (d *Daemon) onAutoStop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.state != StateRecording || d.rec == nil {
		return
	}
	rec := d.rec
	d.rec = nil
	d.autoTimer = nil
	pcm, _, err := rec.Stop()
	if err != nil {
		d.state = StateIdle
		d.logger.Printf("自动停止录音失败: %v", err)
		return
	}
	pcm = truncatePCM(pcm, d.cfg.MaxSeconds)
	d.pendingPCM = pcm
	d.state = StatePending
	d.logger.Printf("录音达到 %d 秒上限，已自动停止，等待 stop 进行识别", d.cfg.MaxSeconds)
}

func (d *Daemon) handleStop() Response {
	var pcm []byte
	d.mu.Lock()
	switch d.state {
	case StateRecording:
		if d.autoTimer != nil {
			d.autoTimer.Stop()
			d.autoTimer = nil
		}
		rec := d.rec
		d.rec = nil
		p, _, err := rec.Stop()
		if err != nil {
			d.state = StateIdle
			d.logger.Printf("停止录音失败: %v", err)
			d.mu.Unlock()
			return Response{OK: false, State: StateIdle, Error: err.Error()}
		}
		pcm = truncatePCM(p, d.cfg.MaxSeconds)
		d.state = StateTranscribing
	case StatePending:
		pcm = d.pendingPCM
		d.pendingPCM = nil
		d.state = StateTranscribing
	default:
		state := d.state
		d.mu.Unlock()
		return Response{OK: false, State: state, Error: "当前没有在录音"}
	}
	d.mu.Unlock()

	audioDur := time.Duration(float64(len(pcm)/recorder.BytesPerSec) * float64(time.Second))
	level := recorder.Analyze(pcm)
	d.logger.Printf("录音结束：%.2fs，电平 %.1f dBFS，峰值 %d，削波采样 %d",
		audioDur.Seconds(), level.DBFS, level.Peak, level.Clips)
	if level.Peak < silencePeakThreshold {
		d.finishTranscribing()
		return Response{OK: false, State: StateIdle, Error: "未检测到声音，请检查麦克风是否静音"}
	}

	result, err := d.client.Transcribe(pcm)
	d.finishTranscribing()
	if err != nil {
		path := d.saveFailed(pcm)
		if path != "" {
			d.logger.Printf("识别失败，原始录音已保存到 %s", path)
		}
		d.logger.Printf("识别失败：%v", err)
		return Response{OK: false, State: StateIdle, Error: "识别失败：" + err.Error()}
	}
	text := ApplyReplacements(strings.TrimSpace(result.Text), d.cfg.Replacements)
	if text == "" {
		return Response{OK: false, State: StateIdle, Error: "未识别到语音内容"}
	}
	d.logger.Printf("识别成功：音频 %.2fs，请求 %d ms，尝试 %d 次，得到 %d 字符（原文 %d 字符）",
		audioDur.Seconds(), result.Latency.Milliseconds(), result.Attempts, len([]rune(text)), len([]rune(result.Text)))
	return Response{
		OK:        true,
		State:     StateIdle,
		Text:      text,
		LatencyMS: result.Latency.Milliseconds(),
		AudioMS:   int64(audioDur.Milliseconds()),
	}
}

func (d *Daemon) finishTranscribing() {
	d.mu.Lock()
	if d.state == StateTranscribing {
		d.state = StateIdle
	}
	d.mu.Unlock()
}

func (d *Daemon) handleCancel() Response {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.autoTimer != nil {
		d.autoTimer.Stop()
		d.autoTimer = nil
	}
	if d.rec != nil {
		d.rec.Abort()
		d.rec = nil
		d.logger.Printf("录音已取消")
	}
	d.pendingPCM = nil
	if d.state != StateTranscribing {
		d.state = StateIdle
	}
	return Response{OK: true, State: d.state}
}

func truncatePCM(pcm []byte, maxSeconds int) []byte {
	maxLen := maxSeconds * recorder.BytesPerSec
	if len(pcm) > maxLen {
		return pcm[:maxLen]
	}
	return pcm
}

func (d *Daemon) saveFailed(pcm []byte) string {
	dir := d.cfg.FailedSaveDir
	if dir == "" {
		return ""
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		d.logger.Printf("创建失败录音目录失败: %v", err)
		return ""
	}
	name := fmt.Sprintf("failed-%s.wav", time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	wav := asr.WAVFromPCM16(pcm, asr.SampleRate, asr.Channels)
	if err := os.WriteFile(path, wav, 0o600); err != nil {
		d.logger.Printf("保存失败录音失败: %v", err)
		return ""
	}
	return path
}

// ApplyReplacements 依次应用用户词典替换规则。
func ApplyReplacements(text string, rules []config.Replacement) string {
	for _, r := range rules {
		if r.From != "" {
			text = strings.ReplaceAll(text, r.From, r.To)
		}
	}
	return text
}
