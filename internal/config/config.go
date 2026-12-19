// Package config 负责 ARVoiceIme daemon 的配置加载与 API Key 读取。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultAPIURL      = "https://api.deepseek.com/v1/tools/asr"
	DefaultMaxSeconds  = 120
	DefaultMaxAttempts = 3
	DefaultTimeoutSec  = 45
	DefaultToggleHotkey = "RightCtrl"
)

// Replacement 是识别结果的后处理替换规则（用于修正稳定的同音/术语错字）。
type Replacement struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// Config 对应 ~/.config/arvoice-ime/config.json。
type Config struct {
	APIURL         string        `json:"api_url"`
	APIKeyFile     string        `json:"api_key_file"`
	Socket         string        `json:"socket"`
	MaxSeconds     int           `json:"max_seconds"`
	RequestTimeout int           `json:"request_timeout_seconds"` // 单次 ASR HTTP 超时（秒）
	MaxAttempts    int           `json:"max_attempts"`           // 含首次在内的最大尝试次数
	Replacements   []Replacement `json:"replacements"`
	FailedSaveDir  string        `json:"failed_save_dir"` // 识别失败的原始录音保存目录（空则保存到默认缓存目录）
	ToggleHotkey   string        `json:"toggle_hotkey"`   // fcitx5 插件开始/结束录音快捷键（如 RightCtrl、F9、Control+Alt+space）
}

// Default 返回默认配置。
func Default() Config {
	return Config{
		APIURL:         DefaultAPIURL,
		APIKeyFile:     "~/.config/arvoice-ime/api_key",
		MaxSeconds:     DefaultMaxSeconds,
		RequestTimeout: DefaultTimeoutSec,
		MaxAttempts:    DefaultMaxAttempts,
		FailedSaveDir:  "~/.cache/arvoice-ime/failed",
		ToggleHotkey:   DefaultToggleHotkey,
	}
}

// DefaultConfigPath 返回默认配置文件路径。
func DefaultConfigPath() string {
	return expandHome("~/.config/arvoice-ime/config.json")
}

// DefaultSocketPath 返回默认 Unix socket 路径（与 fcitx5 addon 保持一致）。
func DefaultSocketPath() string {
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		return filepath.Join(rt, "arvoice-ime.sock")
	}
	return fmt.Sprintf("/tmp/arvoice-ime-%d.sock", os.Getuid())
}

// Load 读取配置文件（不存在时返回默认配置），并用命令行覆盖项覆盖。
// explicitPath 为 true 表示用户显式指定了 --config，此时文件不存在应报错。
func Load(path string, explicitPath bool) (Config, error) {
	cfg := Default()
	if path != "" {
		p := expandHome(path)
		data, err := os.ReadFile(p)
		switch {
		case err == nil:
			// 先以默认值解码，未出现的字段保持默认值。
			if err := json.Unmarshal(data, &cfg); err != nil {
				return cfg, fmt.Errorf("解析配置文件 %s 失败: %w", p, err)
			}
		case errors.Is(err, os.ErrNotExist):
			if explicitPath {
				return cfg, fmt.Errorf("配置文件不存在: %s", p)
			}
		default:
			return cfg, fmt.Errorf("读取配置文件 %s 失败: %w", p, err)
		}
	}
	cfg.APIURL = strings.TrimSpace(cfg.APIURL)
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultAPIURL
	}
	if cfg.MaxSeconds <= 0 || cfg.MaxSeconds > DefaultMaxSeconds {
		return cfg, fmt.Errorf("max_seconds 必须在 1..%d 之间，当前为 %d", DefaultMaxSeconds, cfg.MaxSeconds)
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultTimeoutSec
	}
	if cfg.MaxAttempts < 1 {
		cfg.MaxAttempts = DefaultMaxAttempts
	}
	if cfg.Socket == "" {
		cfg.Socket = DefaultSocketPath()
	}
	cfg.ToggleHotkey = strings.TrimSpace(cfg.ToggleHotkey)
	if cfg.ToggleHotkey == "" {
		cfg.ToggleHotkey = DefaultToggleHotkey
	}
	cfg.Socket = expandHome(cfg.Socket)
	cfg.APIKeyFile = expandHome(cfg.APIKeyFile)
	cfg.FailedSaveDir = expandHome(cfg.FailedSaveDir)
	for i, r := range cfg.Replacements {
		if r.From == "" {
			return cfg, fmt.Errorf("replacements[%d].from 不能为空", i)
		}
	}
	return cfg, nil
}

// LoadAPIKey 按优先级读取 API Key：显式文件参数 > 环境变量 DEEPSEEK_API_KEY > 配置文件指定的文件。
// 永远不会打印 Key 内容。
func LoadAPIKey(cfg Config, cliKeyFile string) (string, error) {
	if cliKeyFile != "" {
		return readKeyFile(expandHome(cliKeyFile))
	}
	if env := strings.TrimSpace(os.Getenv("DEEPSEEK_API_KEY")); env != "" {
		return env, nil
	}
	if cfg.APIKeyFile != "" {
		key, err := readKeyFile(cfg.APIKeyFile)
		if err == nil {
			return key, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", errors.New("未找到 DeepSeek API Key：请设置环境变量 DEEPSEEK_API_KEY，" +
		"或写入 ~/.config/arvoice-ime/api_key（chmod 600），或用 --api-key-file 指定")
}

func readKeyFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("读取 API Key 文件 %s 失败: %w", path, err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		fmt.Fprintf(os.Stderr, "警告：%s 权限为 %o，建议 chmod 600\n", path, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 API Key 文件 %s 失败: %w", path, err)
	}
	key := strings.TrimSpace(string(data))
	if key == "" {
		return "", fmt.Errorf("API Key 文件 %s 为空", path)
	}
	return key, nil
}

func expandHome(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	}
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
