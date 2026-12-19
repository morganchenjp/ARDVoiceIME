// Package asr 封装 DeepSeek 语音识别接口（POST /v1/tools/asr）。
package asr

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	SampleRate  = 16000
	Channels    = 1
	BytesPerSec = SampleRate * Channels * 2 // 16-bit PCM
	MaxBytes    = 8 * 1024 * 1024
	MaxSeconds  = 120
)

// Result 是成功转写的结果。
type Result struct {
	Text       string
	DurationMS int
	RequestID  string
	Latency    time.Duration
	Attempts   int
}

// APIError 表示接口返回的不可重试错误或重试耗尽后的错误。
type APIError struct {
	Status   int // 0 表示网络层错误
	Detail   string
	Attempts int
}

func (e *APIError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("网络错误（尝试 %d 次）：%s", e.Attempts, e.Detail)
	}
	desc := map[int]string{
		400: "音频格式不符合要求或缺少 file 字段",
		401: "API Key 无效或未授权",
		402: "账户余额不足",
		408: "上传超时",
		413: "文件超过 8 MiB",
		429: "并发超过上限或触发限流",
		500: "服务内部错误",
		503: "服务繁忙",
		504: "识别超时",
	}[e.Status]
	if desc == "" {
		desc = "未知错误"
	}
	detail := strings.TrimSpace(e.Detail)
	if len(detail) > 200 {
		detail = detail[:200]
	}
	if detail != "" {
		return fmt.Sprintf("HTTP %d（%s）：%s", e.Status, desc, detail)
	}
	return fmt.Sprintf("HTTP %d（%s）", e.Status, desc)
}

// Client 调用 DeepSeek ASR 接口。
type Client struct {
	URL         string
	APIKey      string
	HTTP        *http.Client
	MaxAttempts int
	RetryBase   time.Duration
	Sleep       func(time.Duration)
}

// New 创建客户端。
func New(url, apiKey string, timeout time.Duration, maxAttempts int) *Client {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &Client{
		URL:         url,
		APIKey:      apiKey,
		HTTP:        &http.Client{Transport: transport, Timeout: timeout},
		MaxAttempts: maxAttempts,
		RetryBase:   time.Second,
		Sleep:       time.Sleep,
	}
}

type wavHeader struct {
	RIFF          [4]byte
	ChunkSize     uint32
	WAVE          [4]byte
	fmtChunk      [4]byte
	FmtSize       uint32
	AudioFormat   uint16
	NumChannels   uint16
	SampleRate    uint32
	ByteRate      uint32
	BlockAlign    uint16
	BitsPerSample uint16
	dataChunk     [4]byte
	DataSize      uint32
}

// WAVFromPCM16 给 16-bit 小端 PCM 加上标准 44 字节 WAV 头。
func WAVFromPCM16(pcm []byte, rate, channels int) []byte {
	dataSize := uint32(len(pcm))
	hdr := wavHeader{
		RIFF:          [4]byte{'R', 'I', 'F', 'F'},
		ChunkSize:     36 + dataSize,
		WAVE:          [4]byte{'W', 'A', 'V', 'E'},
		fmtChunk:      [4]byte{'f', 'm', 't', ' '},
		FmtSize:       16,
		AudioFormat:   1,
		NumChannels:   uint16(channels),
		SampleRate:    uint32(rate),
		ByteRate:      uint32(rate * channels * 2),
		BlockAlign:    uint16(channels * 2),
		BitsPerSample: 16,
		dataChunk:     [4]byte{'d', 'a', 't', 'a'},
		DataSize:      dataSize,
	}
	buf := bytes.NewBuffer(make([]byte, 0, 44+len(pcm)))
	if err := binary.Write(buf, binary.LittleEndian, &hdr); err != nil {
		// 写入内存 buffer 不会失败。
		panic(err)
	}
	buf.Write(pcm)
	return buf.Bytes()
}

// Transcribe 把 16k/单声道/16-bit PCM 编码为 WAV 并调用 ASR 接口。
func (c *Client) Transcribe(pcm []byte) (*Result, error) {
	if len(pcm) == 0 || len(pcm)%2 != 0 {
		return nil, errors.New("录音数据为空或长度非法")
	}
	if float64(len(pcm))/BytesPerSec > float64(MaxSeconds)+0.001 {
		return nil, fmt.Errorf("录音超过接口上限 %d 秒", MaxSeconds)
	}
	wavData := WAVFromPCM16(pcm, SampleRate, Channels)
	if len(wavData) > MaxBytes {
		return nil, fmt.Errorf("录音文件 %.1f MiB 超过接口上限 8 MiB", float64(len(wavData))/(1024*1024))
	}
	body, contentType, err := buildMultipart(wavData)
	if err != nil {
		return nil, err
	}

	var lastErr *APIError
	for attempt := 1; attempt <= c.MaxAttempts; attempt++ {
		start := time.Now()
		req, err := http.NewRequest(http.MethodPost, c.URL, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("构造请求失败: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "arvoice-ime/0.1")

		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = &APIError{Status: 0, Detail: err.Error(), Attempts: attempt}
			if attempt < c.MaxAttempts {
				c.sleepBackoff(attempt)
				continue
			}
			return nil, lastErr
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		latency := time.Since(start)

		if readErr != nil {
			lastErr = &APIError{Status: resp.StatusCode, Detail: "读取响应失败: " + readErr.Error(), Attempts: attempt}
			if attempt < c.MaxAttempts {
				c.sleepBackoff(attempt)
				continue
			}
			return nil, lastErr
		}

		if resp.StatusCode == http.StatusOK {
			var parsed struct {
				RequestID  string `json:"request_id"`
				Text       string `json:"text"`
				DurationMS int    `json:"duration_ms"`
			}
			if err := json.Unmarshal(respBody, &parsed); err != nil {
				return nil, fmt.Errorf("解析 ASR 响应失败: %w", err)
			}
			return &Result{
				Text:       parsed.Text,
				DurationMS: parsed.DurationMS,
				RequestID:  parsed.RequestID,
				Latency:    latency,
				Attempts:   attempt,
			}, nil
		}

		lastErr = &APIError{Status: resp.StatusCode, Detail: string(respBody), Attempts: attempt}
		if retryable(resp.StatusCode) && attempt < c.MaxAttempts {
			c.sleepBackoff(attempt)
			continue
		}
		return nil, lastErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("ASR 请求失败")
}

func (c *Client) sleepBackoff(attempt int) {
	delay := c.RetryBase * time.Duration(1<<(attempt-1))
	if delay > 8*time.Second {
		delay = 8 * time.Second
	}
	if c.Sleep != nil {
		c.Sleep(delay)
	}
}

func retryable(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}

func buildMultipart(wavData []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(wavData); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}
