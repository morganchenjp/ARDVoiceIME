// Package recorder 通过 pw-record 采集 16kHz/单声道/16-bit PCM 音频。
package recorder

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const (
	Rate        = 16000
	Channels    = 1
	BytesPerSec = Rate * Channels * 2
)

// Recorder 表示一次进行中的录音。
type Recorder struct {
	cmd     *exec.Cmd
	rawPath string
	stderr  bytes.Buffer
	started time.Time
	done    chan error
}

// Start 启动 pw-record，把原始 PCM 写入临时文件。
func Start() (*Recorder, error) {
	bin, err := exec.LookPath("pw-record")
	if err != nil {
		return nil, errors.New("未找到 pw-record（请安装 pipewire-bin）")
	}
	f, err := os.CreateTemp("", "arvoice-rec-*.raw")
	if err != nil {
		return nil, fmt.Errorf("创建临时录音文件失败: %w", err)
	}
	rawPath := f.Name()
	f.Close()

	cmd := exec.Command(bin,
		"--rate", fmt.Sprint(Rate),
		"--channels", fmt.Sprint(Channels),
		"--format", "s16",
		rawPath,
	)
	r := &Recorder{cmd: cmd, rawPath: rawPath, started: time.Now(), done: make(chan error, 1)}
	cmd.Stderr = &r.stderr
	if err := cmd.Start(); err != nil {
		os.Remove(rawPath)
		return nil, fmt.Errorf("启动 pw-record 失败: %w", err)
	}
	go func() { r.done <- cmd.Wait() }()
	return r, nil
}

// Stop 结束录音并返回 PCM 数据与音频时长。
func (r *Recorder) Stop() ([]byte, time.Duration, error) {
	if r.cmd.Process != nil {
		_ = r.cmd.Process.Signal(syscall.SIGINT)
	}
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		_ = r.cmd.Process.Kill()
		<-r.done
	}
	data, err := os.ReadFile(r.rawPath)
	os.Remove(r.rawPath)
	if err != nil {
		return nil, 0, fmt.Errorf("读取录音文件失败: %w", err)
	}
	if len(data) == 0 {
		msg := r.stderr.String()
		if msg == "" {
			msg = "未录到任何音频数据"
		}
		return nil, 0, fmt.Errorf("录音失败: %s", msg)
	}
	if len(data)%2 != 0 {
		data = data[:len(data)-1]
	}
	dur := time.Duration(float64(len(data)/BytesPerSec) * float64(time.Second))
	return data, dur, nil
}

// Abort 丢弃本次录音。
func (r *Recorder) Abort() {
	if r.cmd.Process != nil {
		_ = r.cmd.Process.Signal(syscall.SIGINT)
	}
	select {
	case <-r.done:
	case <-time.After(1 * time.Second):
		_ = r.cmd.Process.Kill()
		<-r.done
	}
	os.Remove(r.rawPath)
}

// Stderr 返回 pw-record 的标准错误输出（用于诊断）。
func (r *Recorder) Stderr() string {
	return r.stderr.String()
}

// Analyze 计算 PCM 的 RMS、峰值和 dBFS，用于检测静音或削波。
type Level struct {
	RMS   float64
	Peak  int
	DBFS  float64
	Clips int
}

func Analyze(pcm []byte) Level {
	n := len(pcm) / 2
	if n == 0 {
		return Level{DBFS: -120}
	}
	var sumSq float64
	peak := 0
	clips := 0
	for i := 0; i < n; i++ {
		s := int(int16(uint16(pcm[2*i]) | uint16(pcm[2*i+1])<<8))
		if s < 0 {
			if s == -32768 {
				clips++
				peak = 32768
			}
			s = -s
		} else if s >= 32767 {
			clips++
			s = 32767
		}
		if s > peak {
			peak = s
		}
		sumSq += float64(s) * float64(s)
	}
	rms := math.Sqrt(sumSq / float64(n))
	dbfs := -120.0
	if rms > 0 {
		dbfs = 20 * math.Log10(rms/32768.0)
	}
	return Level{RMS: rms, Peak: peak, DBFS: dbfs, Clips: clips}
}
