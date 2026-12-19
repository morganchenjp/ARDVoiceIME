// 命令 arvoiced 是 ARVoiceIme 的常驻服务：Unix socket 接收 start/stop/cancel，
// 调用 pw-record 录音并请求 DeepSeek 语音识别接口。
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"arvoice-ime/internal/asr"
	"arvoice-ime/internal/config"
	"arvoice-ime/internal/daemon"
)

func main() {
	var (
		configPath  = flag.String("config", config.DefaultConfigPath(), "配置文件路径")
		socketPath  = flag.String("socket", "", "Unix socket 路径（覆盖配置）")
		apiURL      = flag.String("api-url", "", "ASR 接口地址（覆盖配置，调试用）")
		apiKeyFile  = flag.String("api-key-file", "", "API Key 文件（优先级最高）")
		showVersion = flag.Bool("version", false, "打印版本号")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("arvoiced 0.1.0")
		return
	}

	logger := log.New(os.Stderr, "arvoiced: ", log.LstdFlags)

	cfgPath := *configPath
	explicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			explicit = true
		}
	})
	cfg, err := config.Load(cfgPath, explicit)
	if err != nil {
		logger.Fatalf("配置错误：%v", err)
	}
	if *socketPath != "" {
		cfg.Socket = *socketPath
	}
	if *apiURL != "" {
		cfg.APIURL = *apiURL
	}

	apiKey, err := config.LoadAPIKey(cfg, *apiKeyFile)
	if err != nil {
		logger.Fatalf("%v", err)
	}

	client := asr.New(cfg.APIURL, apiKey, time.Duration(cfg.RequestTimeout)*time.Second, cfg.MaxAttempts)
	d := daemon.New(cfg, client, logger)
	if err := d.Listen(); err != nil {
		logger.Fatalf("%v", err)
	}
	logger.Printf("已监听 %s（接口 %s，最长 %d 秒）", cfg.Socket, cfg.APIURL, cfg.MaxSeconds)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		logger.Printf("收到退出信号，正在关闭…")
		d.Close()
	}()

	if err := d.Serve(); err != nil {
		logger.Fatalf("服务退出：%v", err)
	}
	logger.Printf("已退出")
}
