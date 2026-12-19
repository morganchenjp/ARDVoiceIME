package daemon

import (
	"testing"

	"arvoice-ime/internal/config"
)

func TestApplyReplacements(t *testing.T) {
	rules := []config.Replacement{
		{From: "去从", To: "去重"},
		{From: "驱虫", To: "去重"},
	}
	in := "创建新tag时，要自动去从。后面又一次驱虫。"
	want := "创建新tag时，要自动去重。后面又一次去重。"
	if got := ApplyReplacements(in, rules); got != want {
		t.Fatalf("ApplyReplacements() = %q, want %q", got, want)
	}
}

func TestTruncatePCM(t *testing.T) {
	pcm := make([]byte, 32000*130) // 130s
	got := truncatePCM(pcm, 120)
	if len(got) != 32000*120 {
		t.Fatalf("len = %d, want %d", len(got), 32000*120)
	}
	short := make([]byte, 32000)
	if got := truncatePCM(short, 120); len(got) != len(short) {
		t.Fatalf("short pcm changed length")
	}
}
