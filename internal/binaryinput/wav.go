package binaryinput

import (
	"context"
	"encoding/binary"
	"errors"

	"ttc/internal/blobcache"
	"ttc/internal/prompts"
)

// wavDurationMS walks RIFF chunks without decoding or copying sample data.
func wavDurationMS(ctx context.Context, data []byte) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	invalid := errors.New(prompts.BinaryInvalidAudio)
	le := binary.LittleEndian
	if len(data) < 12 || len(data) > blobcache.MaxBytes || string(data[:4]) != "RIFF" ||
		le.Uint32(data[4:]) != uint32(len(data)-8) || string(data[8:12]) != "WAVE" {
		return 0, invalid
	}
	var format []byte
	var duration int64
	for rest := data[12:]; len(rest) > 0; {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		if len(rest) < 8 {
			return 0, invalid
		}
		size := int64(le.Uint32(rest[4:]))
		end := 8 + size + size%2 // RIFF chunks are word-aligned.
		if end > int64(len(rest)) {
			return 0, invalid
		}
		switch string(rest[:4]) {
		case "fmt ":
			if format != nil {
				return 0, invalid
			}
			format = rest[8 : 8+size]
		case "data":
			if duration != 0 || size == 0 || !validWAVFormat(format) || size%int64(le.Uint16(format[12:])) != 0 {
				return 0, invalid
			}
			bytesPerSecond := int64(le.Uint32(format[8:]))
			duration = (size*1000 + bytesPerSecond - 1) / bytesPerSecond
		}
		rest = rest[end:]
	}
	if duration == 0 {
		return 0, invalid
	}
	return duration, nil
}

func validWAVFormat(f []byte) bool {
	le := binary.LittleEndian
	if len(f) < 16 {
		return false
	}
	codec := le.Uint16(f)
	channels := int64(le.Uint16(f[2:]))
	rate := int64(le.Uint32(f[4:]))
	byteRate := int64(le.Uint32(f[8:]))
	frameSize := int64(le.Uint16(f[12:]))
	bits := le.Uint16(f[14:])
	if codec == 0xfffe { // WAVE_FORMAT_EXTENSIBLE: codec is in the subtype GUID.
		if len(f) != 40 || le.Uint16(f[16:]) != 22 || le.Uint16(f[18:]) > bits ||
			string(f[26:]) != "\x00\x00\x00\x00\x10\x00\x80\x00\x00\xaa\x00\x38\x9b\x71" {
			return false
		}
		codec = le.Uint16(f[24:])
	} else if len(f) != 16 && (len(f) != 18 || le.Uint16(f[16:]) != 0) {
		return false
	}
	pcm := codec == 1 && (bits == 8 || bits == 16 || bits == 24 || bits == 32)
	floating := codec == 3 && (bits == 32 || bits == 64)
	return (pcm || floating) && channels > 0 && rate > 0 &&
		frameSize == channels*int64(bits/8) && byteRate == rate*frameSize
}
