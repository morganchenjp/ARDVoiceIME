package recorder

import (
	"encoding/binary"
	"math"
	"testing"
)

func makePCM(samples ...int16) []byte {
	b := make([]byte, 2*len(samples))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[2*i:], uint16(s))
	}
	return b
}

func TestAnalyzeSilence(t *testing.T) {
	lvl := Analyze(makePCM(0, 0, 0, 0))
	if lvl.Peak != 0 || lvl.Clips != 0 || lvl.DBFS > -100 {
		t.Fatalf("unexpected silence level: %+v", lvl)
	}
}

func TestAnalyzeSineAndClipping(t *testing.T) {
	const n = 1600
	pcm := make([]byte, 2*n)
	for i := 0; i < n; i++ {
		v := int16(10000 * math.Sin(2*math.Pi*440*float64(i)/Rate))
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v))
	}
	lvl := Analyze(pcm)
	if lvl.Peak < 9900 || lvl.Peak > 10100 {
		t.Errorf("peak = %d, want ~10000", lvl.Peak)
	}
	if lvl.Clips != 0 {
		t.Errorf("clips = %d, want 0", lvl.Clips)
	}
	if lvl.DBFS < -15 || lvl.DBFS > -12 {
		t.Errorf("dBFS = %.1f, want ~-13.3 (sine RMS = peak/sqrt2)", lvl.DBFS)
	}

	clipped := Analyze(makePCM(32767, -32768, 32000))
	if clipped.Clips != 2 {
		t.Errorf("clips = %d, want 2", clipped.Clips)
	}
	if clipped.Peak != 32768 {
		t.Errorf("peak = %d, want 32768", clipped.Peak)
	}
}
