package asr

import (
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWAVFromPCM16Header(t *testing.T) {
	pcm := make([]byte, 3200) // 0.1s @16k mono s16
	wav := WAVFromPCM16(pcm, 16000, 1)
	if len(wav) != 44+len(pcm) {
		t.Fatalf("wav length = %d, want %d", len(wav), 44+len(pcm))
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" ||
		string(wav[12:16]) != "fmt " || string(wav[36:40]) != "data" {
		t.Fatalf("unexpected header: %q", wav[:44])
	}
	if got := binary.LittleEndian.Uint32(wav[24:28]); got != 16000 {
		t.Errorf("sample rate = %d", got)
	}
	if got := binary.LittleEndian.Uint16(wav[22:24]); got != 1 {
		t.Errorf("channels = %d", got)
	}
	if got := binary.LittleEndian.Uint32(wav[40:44]); got != uint32(len(pcm)) {
		t.Errorf("data size = %d", got)
	}
}

func TestTranscribeSuccess(t *testing.T) {
	var gotAuth, gotCT string
	var gotLen int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		gotLen = len(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"request_id":"req-1","text":"你好，世界。","duration_ms":1500}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "sk-test", 5*time.Second, 3)
	pcm := make([]byte, 32000) // 1s
	res, err := c.Transcribe(pcm)
	if err != nil {
		t.Fatalf("Transcribe error: %v", err)
	}
	if res.Text != "你好，世界。" || res.RequestID != "req-1" || res.DurationMS != 1500 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if gotAuth != "Bearer sk-test" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if !strings.HasPrefix(gotCT, "multipart/form-data; boundary=") {
		t.Errorf("Content-Type = %q", gotCT)
	}
	if gotLen < 44+len(pcm) {
		t.Errorf("multipart body too small: %d", gotLen)
	}
}

func TestTranscribeRetryOn503(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"busy"}`))
			return
		}
		_, _ = w.Write([]byte(`{"request_id":"r","text":"ok","duration_ms":320}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "sk", 5*time.Second, 3)
	c.Sleep = func(time.Duration) {}
	res, err := c.Transcribe(make([]byte, 10240))
	if err != nil {
		t.Fatalf("Transcribe error: %v", err)
	}
	if res.Text != "ok" || res.Attempts != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestTranscribeNoRetryOn401(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid key"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "bad", 5*time.Second, 3)
	c.Sleep = func(time.Duration) {}
	_, err := c.Transcribe(make([]byte, 32000))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("unexpected error: %v", err)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

func TestTranscribeRejectsBadInput(t *testing.T) {
	c := New("http://127.0.0.1:1/unused", "k", time.Second, 1)
	if _, err := c.Transcribe(nil); err == nil {
		t.Error("expected error for empty pcm")
	}
	if _, err := c.Transcribe(make([]byte, 3)); err == nil {
		t.Error("expected error for odd-length pcm")
	}
	tooLong := make([]byte, (MaxSeconds+2)*BytesPerSec)
	if _, err := c.Transcribe(tooLong); err == nil {
		t.Error("expected error for audio over 120s")
	}
}
