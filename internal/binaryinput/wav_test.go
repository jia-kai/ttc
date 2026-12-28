package binaryinput

import (
	"context"
	"encoding/binary"
	"testing"

	"ttc/internal/prompts"
	"ttc/internal/testaudio"
)

func wavWithChunks(chunks ...[]byte) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WAVE")
	for _, chunk := range chunks {
		b = append(b, chunk...)
	}
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

func TestWAVDurationMS(t *testing.T) {
	wav := testaudio.WAV()
	format, data := wav[12:36], wav[36:]
	metadata := []byte("JUNK\x01\x00\x00\x00x\x00")
	oneFrame := []byte("data\x02\x00\x00\x00\x00\x00")
	floating := testaudio.WAV()[12:36]
	floating[8], floating[10], floating[20], floating[22] = 3, 2, 8, 32 // stereo float32
	binary.LittleEndian.PutUint32(floating[16:], 64000)
	extended := append(testaudio.WAV()[12:36:36], 22, 0, 16, 0, 4, 0, 0, 0,
		1, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71)
	extended[4], extended[8], extended[9] = 40, 0xfe, 0xff
	for _, tc := range []struct {
		name string
		wav  []byte
		want int64
	}{
		{"PCM16", wav, 1000},
		{"metadata", wavWithChunks(metadata, format, metadata, oneFrame, metadata), 1},
		{"float", wavWithChunks(floating, data), 250},
		{"extensible", wavWithChunks(extended, data), 1000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := wavDurationMS(t.Context(), tc.wav); got != tc.want || err != nil {
				t.Fatalf("got %d ms, %v; want %d ms", got, err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := wavDurationMS(ctx, wav); err != context.Canceled {
		t.Fatalf("got %v; want cancellation", err)
	}
}

func TestWAVInvalid(t *testing.T) {
	wav := testaudio.WAV()
	format, data := wav[12:36], wav[36:]
	change := func(offset int, value byte) []byte {
		b := testaudio.WAV()
		b[offset] = value
		return b
	}
	for name, b := range map[string][]byte{
		"short":            wav[:11],
		"signature":        change(8, 'X'),
		"RIFF size":        wav[:len(wav)-1],
		"compressed":       change(20, 7),
		"channels":         change(22, 0),
		"rate":             change(24, 0),
		"byte rate":        change(28, 0),
		"alignment":        change(32, 0),
		"bits":             change(34, 8),
		"missing data":     wavWithChunks(format),
		"missing format":   wavWithChunks(data),
		"duplicate format": wavWithChunks(format, format, data),
		"duplicate data":   wavWithChunks(format, data, data),
		"empty":            wavWithChunks(format, []byte("data\x00\x00\x00\x00")),
		"partial frame":    wavWithChunks(format, []byte("data\x01\x00\x00\x00xx")),
		"truncated header": wavWithChunks(format, data, []byte("LIST")),
		"missing pad":      wavWithChunks(format, data, []byte("JUNK\x01\x00\x00\x00x")),
		"oversized chunk":  wavWithChunks(format, []byte("data\xff\xff\xff\xff")),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := wavDurationMS(t.Context(), b); got != 0 || err == nil || err.Error() != prompts.BinaryInvalidAudio {
				t.Fatalf("got %d ms, %v; want invalid audio", got, err)
			}
		})
	}
}
