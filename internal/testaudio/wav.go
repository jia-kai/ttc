// Package testaudio provides generated audio fixtures for tests.
package testaudio

import "encoding/binary"

// WAV returns a fresh WAV containing one second of silent 8 kHz mono PCM16.
func WAV() []byte {
	const sampleRate = 8000
	const dataSize = sampleRate * 2
	b := make([]byte, 44+dataSize)
	le := binary.LittleEndian
	copy(b, "RIFF")
	le.PutUint32(b[4:], 36+dataSize)
	copy(b[8:], "WAVEfmt ")
	le.PutUint32(b[16:], 16) // fmt chunk size
	le.PutUint16(b[20:], 1)  // PCM
	le.PutUint16(b[22:], 1)  // channels
	le.PutUint32(b[24:], sampleRate)
	le.PutUint32(b[28:], sampleRate*2) // bytes per second
	le.PutUint16(b[32:], 2)            // block alignment
	le.PutUint16(b[34:], 16)           // bits per sample
	copy(b[36:], "data")
	le.PutUint32(b[40:], dataSize)
	return b
}
