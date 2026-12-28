package binaryinput

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"ttc/internal/prompts"
)

// Bound concurrent snapshots and external decoders across parallel tool batches.
var audioSlots = make(chan struct{}, 2)

// validateAudio checks the container and returns its duration rounded up to ms.
// Probe only during admission, never while estimating or replaying the original.
func validateAudio(ctx context.Context, data []byte, mime string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if mime == "audio/wav" {
		return wavDurationMS(ctx, data)
	}
	var format string
	switch mime {
	case "audio/mpeg":
		format = "mp3"
	case "audio/mp4":
		if !mp4Brand(data) {
			return 0, errors.New(prompts.BinaryInvalidAudio)
		}
		format = "mp4"
	case "audio/webm":
		if !webmHeader(data) {
			return 0, errors.New(prompts.BinaryInvalidAudio)
		}
		format = "webm"
	case "audio/ogg":
		format = "ogg"
	default:
		return 0, errors.New(prompts.BinaryInvalidAudio)
	}
	// MP4 indexes and Ogg durations can require seeks. Give ffprobe only the
	// snapshot, not the original path or access to external media references.
	fd, err := unix.MemfdCreate("ttc-audio", unix.MFD_CLOEXEC)
	if err != nil {
		return 0, fmt.Errorf(prompts.BinaryAudioProbeFailed, err)
	}
	file := os.NewFile(uintptr(fd), "ttc-audio")
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return 0, fmt.Errorf(prompts.BinaryAudioProbeFailed, err)
	}
	if _, err := file.Seek(0, 0); err != nil {
		return 0, fmt.Errorf(prompts.BinaryAudioProbeFailed, err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, "ffprobe", "-v", "error", "-protocol_whitelist", "fd",
		"-format_whitelist", "mp3,mov,matroska,ogg", "-max_streams", "8", "-max_alloc", "33554432",
		"-count_packets", "-show_entries", "stream=codec_type,codec_name,sample_rate,nb_read_packets:stream_disposition=attached_pic:format=format_name,duration",
		"-of", "json", "-i", "fd:")
	cmd.Stdin = file
	cmd.Env = []string{"LC_ALL=C"}
	var diagnostics probeErrors
	cmd.Stderr = &diagnostics
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if probeCtx.Err() != nil {
		return 0, errors.New(prompts.BinaryAudioProbeTimeout)
	}
	// A truncated container can still yield metadata and a zero exit status.
	if err != nil || len(diagnostics) != 0 {
		var exit *exec.ExitError
		if (err != nil && !errors.As(err, &exit)) || bytes.Contains(diagnostics, []byte("Protocol not found")) {
			return 0, errors.New(prompts.BinaryAudioProbeRequired)
		}
		return 0, errors.New(prompts.BinaryInvalidAudio)
	}
	return probeDurationMS(out, format)
}

// Media errors can be repetitive and contain arbitrary file data. Retain just
// enough to recognize older ffprobe builds without exposing output to the model.
type probeErrors []byte

func (p *probeErrors) Write(b []byte) (int, error) {
	*p = append(*p, b[:min(len(b), 1024-len(*p))]...)
	return len(b), nil
}

// ffprobe lists all demuxer aliases, including QuickTime for MP4 and Matroska
// for WebM. Check the major brand or EBML DocType in the original as well.
func mp4Brand(data []byte) bool {
	if len(data) < 16 || string(data[4:8]) != "ftyp" {
		return false
	}
	switch string(data[8:12]) {
	case "M4A ", "M4B ", "mp41", "mp42", "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "dash":
		return true
	}
	return false
}

func webmHeader(data []byte) bool {
	if !bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3")) {
		return false
	}
	header, _ := ebmlValue(data[4:])
	for len(header) > 0 {
		n := 1 + bits.LeadingZeros8(header[0])
		if n > 4 || n > len(header) {
			return false
		}
		value, rest := ebmlValue(header[n:])
		if string(header[:n]) == "\x42\x82" {
			return string(value) == "webm"
		}
		header = rest
	}
	return false
}

// ebmlValue consumes a variable-length size and its payload. Invalid or
// indefinite sizes cannot delimit header elements and terminate the scan.
func ebmlValue(b []byte) ([]byte, []byte) {
	if len(b) == 0 || b[0] == 0 {
		return nil, nil
	}
	n := 1 + bits.LeadingZeros8(b[0])
	if n > len(b) {
		return nil, nil
	}
	size := uint64(b[0] & (0xff >> n))
	for _, v := range b[1:n] {
		size = size<<8 | uint64(v)
	}
	b = b[n:]
	if size > uint64(len(b)) || size == 1<<(7*n)-1 {
		return nil, nil
	}
	return b[:size], b[size:]
}

func probeDurationMS(out []byte, format string) (int64, error) {
	var info struct {
		Format struct {
			Names    string `json:"format_name"`
			Duration string `json:"duration"`
		}
		Streams []struct {
			Type        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			SampleRate  int64  `json:"sample_rate,string"`
			Packets     int    `json:"nb_read_packets,string"`
			Disposition struct {
				Cover int `json:"attached_pic"`
			}
		}
	}
	invalid := errors.New(prompts.BinaryInvalidAudio)
	if json.Unmarshal(out, &info) != nil || !slices.Contains(strings.Split(info.Format.Names, ","), format) {
		return 0, invalid
	}
	d, err := time.ParseDuration(info.Format.Duration + "s")
	if err != nil || d <= 0 {
		return 0, invalid
	}
	var audio bool
	for _, stream := range info.Streams {
		if stream.Type == "video" && stream.Disposition.Cover == 1 {
			continue
		}
		if stream.Type != "audio" || stream.Packets <= 0 || stream.Codec == "" {
			return 0, invalid
		}
		if format == "mp3" {
			// A truncated MP3 may retain the original duration in its Xing
			// header. Compare against actual frames, allowing encoder padding.
			samples := int64(1152)
			if stream.SampleRate < 32000 { // MPEG-2 and MPEG-2.5 Layer III
				samples = 576
			}
			if stream.Codec != "mp3" || stream.SampleRate <= 0 || d.Milliseconds() > (int64(stream.Packets)+2)*samples*1000/stream.SampleRate {
				return 0, invalid
			}
		}
		audio = true
	}
	if !audio {
		return 0, invalid
	}
	return (d - 1).Milliseconds() + 1, nil
}
