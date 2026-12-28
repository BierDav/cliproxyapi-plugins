package speech

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// PCM turns a RIFF WAV file of 16-bit PCM into 16 kHz mono PCM: channels are
// averaged and other sample rates resampled linearly.
func PCM(data []byte) ([]byte, error) {
	if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("not a RIFF WAVE file")
	}
	var channels, bits uint16
	var rate uint32
	var samples []byte
	haveFormat := false
	for off := 12; off+8 <= len(data); {
		id := string(data[off : off+4])
		size := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		body := off + 8
		end := body + size
		if size < 0 || end > len(data) {
			// Streamed WAVs leave the data size open (0 or too large): take the rest.
			if id == "data" {
				end = len(data)
			} else {
				return nil, fmt.Errorf("chunk %q is cut off", id)
			}
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return nil, errors.New("fmt chunk is too short")
			}
			format := binary.LittleEndian.Uint16(data[body:])
			channels = binary.LittleEndian.Uint16(data[body+2:])
			rate = binary.LittleEndian.Uint32(data[body+4:])
			bits = binary.LittleEndian.Uint16(data[body+14:])
			// 0xFFFE is WAVE_FORMAT_EXTENSIBLE, whose PCM subformat is the same layout.
			if format != 1 && format != 0xFFFE {
				return nil, fmt.Errorf("format %d is not PCM", format)
			}
			haveFormat = true
		case "data":
			if size == 0 {
				end = len(data)
			}
			samples = data[body:end]
		}
		off = end + (end-body)%2
	}
	if !haveFormat {
		return nil, errors.New("no fmt chunk")
	}
	if samples == nil {
		return nil, errors.New("no data chunk")
	}
	if bits != 16 {
		return nil, fmt.Errorf("%d-bit samples; send 16-bit PCM", bits)
	}
	if channels == 0 || rate < 4000 || rate > 192000 {
		return nil, fmt.Errorf("%d channels at %d Hz", channels, rate)
	}
	frame := int(channels) * 2
	frames := len(samples) / frame
	mono := make([]int16, frames)
	for i := range frames {
		sum := 0
		for c := range int(channels) {
			sum += int(int16(binary.LittleEndian.Uint16(samples[i*frame+c*2:])))
		}
		mono[i] = int16(sum / int(channels))
	}
	if rate != SampleRate {
		mono = resample(mono, int(rate), SampleRate)
	}
	out := make([]byte, len(mono)*2)
	for i, s := range mono {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out, nil
}

func resample(in []int16, from, to int) []int16 {
	if len(in) == 0 {
		return in
	}
	n := int(int64(len(in)) * int64(to) / int64(from))
	out := make([]int16, n)
	for i := range n {
		pos := float64(i) * float64(from) / float64(to)
		j := int(pos)
		if j >= len(in)-1 {
			out[i] = in[len(in)-1]
			continue
		}
		frac := pos - float64(j)
		out[i] = int16(float64(in[j])*(1-frac) + float64(in[j+1])*frac)
	}
	return out
}

// WAV puts 16 kHz mono 16-bit PCM into a WAV file.
func WAV(pcm []byte) []byte {
	out := make([]byte, 0, 44+len(pcm))
	out = append(out, "RIFF"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(36+len(pcm)))
	out = append(out, "WAVEfmt "...)
	out = binary.LittleEndian.AppendUint32(out, 16)
	out = binary.LittleEndian.AppendUint16(out, 1) // PCM
	out = binary.LittleEndian.AppendUint16(out, 1) // mono
	out = binary.LittleEndian.AppendUint32(out, SampleRate)
	out = binary.LittleEndian.AppendUint32(out, BytesPerSecond)
	out = binary.LittleEndian.AppendUint16(out, 2) // bytes per frame
	out = binary.LittleEndian.AppendUint16(out, 16)
	out = append(out, "data"...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(pcm)))
	return append(out, pcm...)
}
