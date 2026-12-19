// 命令 arvoice-ctl 用于在终端调试 arvoiced（与 fcitx5 addon 使用同一 Unix socket 协议）。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"time"

	"arvoice-ime/internal/config"
)

type request struct {
	Cmd string `json:"cmd"`
}

type response struct {
	OK        bool   `json:"ok"`
	State     string `json:"state"`
	Text      string `json:"text"`
	Error     string `json:"error"`
	LatencyMS int64  `json:"latency_ms"`
	AudioMS   int64  `json:"audio_ms"`
}

func main() {
	socket := flag.String("socket", "", "Unix socket 路径（默认 $XDG_RUNTIME_DIR/arvoice-ime.sock）")
	timeout := flag.Duration("timeout", 90*time.Second, "等待响应的最长时间")
	raw := flag.Bool("raw", false, "输出原始 JSON")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "用法: arvoice-ctl [flags] <start|stop|cancel|status|ping>\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}
	cmd := flag.Arg(0)
	path := *socket
	if path == "" {
		path = config.DefaultSocketPath()
	}

	conn, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "连接 %s 失败: %v\n", path, err)
		os.Exit(1)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(*timeout))
	if err := json.NewEncoder(conn).Encode(request{Cmd: cmd}); err != nil {
		fmt.Fprintf(os.Stderr, "发送请求失败: %v\n", err)
		os.Exit(1)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		fmt.Fprintf(os.Stderr, "读取响应失败: %v\n", err)
		os.Exit(1)
	}
	if *raw {
		os.Stdout.Write(line)
	}
	var resp response
	if err := json.Unmarshal(line, &resp); err != nil {
		fmt.Fprintf(os.Stderr, "解析响应失败: %v\n原始响应: %s\n", err, string(line))
		os.Exit(1)
	}
	if !resp.OK {
		fmt.Fprintf(os.Stderr, "错误（state=%s）: %s\n", resp.State, resp.Error)
		if *raw {
			os.Exit(1)
		}
		os.Exit(1)
	}
	if *raw {
		return
	}
	switch cmd {
	case "stop":
		fmt.Println(resp.Text)
		fmt.Fprintf(os.Stderr, "[音频 %.2fs, 请求 %d ms, state=%s]\n",
			float64(resp.AudioMS)/1000, resp.LatencyMS, resp.State)
	default:
		fmt.Printf("ok state=%s\n", resp.State)
	}
}
