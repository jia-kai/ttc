package binaryinput

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"testing"

	"ttc/internal/prompts"
	"ttc/internal/testaudio"
)

func TestAudioContainerIdentity(t *testing.T) {
	for _, brand := range []string{"M4A ", "isom", "mp42", "qt  ", "3gp4"} {
		data := []byte("\x00\x00\x00\x10ftyp" + brand + "\x00\x00\x00\x00")
		if mp4Brand(data) != (brand != "qt  " && brand != "3gp4") {
			t.Errorf("wrong MP4 brand classification for %q", brand)
		}
	}
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"\x8b\x42\x86\x81\x01\x42\x82\x84webm", true},
		{"\x40\x07\x42\x82\x84webm", true},
		{"\x8b\x42\x82\x88matroska", false},
		{"\x87\x42\x82\x84web", false},
		{"\x87\x42\x82\xffwebm", false},
		{"\x87\x42\x82\x00webm", false},
	} {
		if webmHeader([]byte("\x1a\x45\xdf\xa3"+tc.header)) != tc.want {
			t.Errorf("wrong EBML header classification: %x", tc.header)
		}
	}
}

func TestAudioProbeMetadata(t *testing.T) {
	truncated := `{"streams":[{"codec_type":"audio","codec_name":"mp3","sample_rate":"44100","nb_read_packets":"20"}],"format":{"format_name":"mp3","duration":"60.00"}}`
	if _, err := probeDurationMS([]byte(truncated), "mp3"); err == nil {
		t.Fatal("accepted MP3 missing most frames")
	}
	const audio = `{"codec_type":"audio","codec_name":"aac","nb_read_packets":"10"}`
	const video = `{"codec_type":"video","codec_name":"h264","nb_read_packets":"10"}`
	const cover = `{"codec_type":"video","disposition":{"attached_pic":1}}`
	for _, tc := range []struct {
		streams, duration, format string
		want                      int64
	}{
		{audio, "1.000001", "mp4", 1001},
		{audio + "," + cover, "2.000000", "mp4", 2000},
		{cover, "1", "mp4", 0},
		{audio + "," + video, "1", "mp4", 0},
		{audio, "1", "mp3", 0},
		{audio, "N/A", "mp4", 0},
		{audio, "0", "mp4", 0},
		{`{"codec_type":"audio","codec_name":"aac"}`, "1", "mp4", 0},
	} {
		raw := `{"streams":[` + tc.streams + `],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"` + tc.duration + `"}}`
		if got, err := probeDurationMS([]byte(raw), tc.format); got != tc.want || (err != nil) != (tc.want == 0) {
			t.Errorf("%s as %s: got %d, %v; want %d ms", raw, tc.format, got, err, tc.want)
		}
	}
}

func TestAudioProbeDependency(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := validateAudio(t.Context(), testaudio.WAV(), "audio/wav"); err != nil {
		t.Fatal(err)
	}
	if _, err := validateAudio(t.Context(), []byte("ID3"), "audio/mpeg"); err == nil || err.Error() != prompts.BinaryAudioProbeRequired {
		t.Fatal("missing ffprobe diagnostic:", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := validateAudio(ctx, nil, "audio/mpeg"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestAudioProbeMP3(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "ffprobe", "-v", "error", "-protocols").Output()
	if err != nil || !bytes.Contains(out, []byte("\n  fd\n")) {
		t.Skip("ffprobe with fd protocol not installed")
	}
	// 32 silent MPEG-1 Layer III frames, 128 kb/s, 44.1 kHz, no padding.
	frame := make([]byte, 417)
	copy(frame, "\xff\xfb\x90\x00")
	clip := bytes.Repeat(frame, 32)
	if got, err := validateAudio(t.Context(), clip, "audio/mpeg"); err != nil || got < 830 || got > 840 {
		t.Fatalf("MP3 duration = %d ms, %v", got, err)
	}
	if _, err := validateAudio(t.Context(), clip, "audio/ogg"); err == nil {
		t.Fatal("wrong container accepted")
	}
	if _, err := validateAudio(t.Context(), clip[:8], "audio/mpeg"); err == nil {
		t.Fatal("truncated header accepted")
	}
}
