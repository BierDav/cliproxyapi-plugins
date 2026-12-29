package speech

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
	"time"
)

func wav(rate, channels int, samples []int16) []byte {
	var b bytes.Buffer
	data := len(samples) * 2
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+data))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(data))
	for _, s := range samples {
		_ = binary.Write(&b, binary.LittleEndian, s)
	}
	return b.Bytes()
}

func TestWAVToPCM(t *testing.T) {
	in := []int16{1, -2, 300, -32768, 32767}
	pcm, err := PCM(wav(16000, 1, in))
	if err != nil {
		t.Fatal(err)
	}
	for i, s := range in {
		if got := int16(binary.LittleEndian.Uint16(pcm[i*2:])); got != s {
			t.Fatalf("sample %d = %d, want %d", i, got, s)
		}
	}
	stereo := make([]int16, 48000*2) // one second at 48 kHz, two channels
	for i := range stereo {
		stereo[i] = int16(100 * (i % 2))
	}
	pcm, err = PCM(wav(48000, 2, stereo))
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != 16000*2 {
		t.Fatalf("48 kHz stereo became %d bytes, want one second at 16 kHz", len(pcm))
	}
	if got := int16(binary.LittleEndian.Uint16(pcm[100:])); got != 50 {
		t.Fatalf("channels averaged to %d, want 50", got)
	}
	for _, bad := range [][]byte{[]byte("nope"), []byte("RIFF\x00\x00\x00\x00WAVE")} {
		if _, err := PCM(bad); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
	eight := wav(16000, 1, nil)
	binary.LittleEndian.PutUint16(eight[34:], 8)
	if _, err := PCM(eight); err == nil {
		t.Fatal("8-bit audio was accepted")
	}
}

func TestWAVRoundTrip(t *testing.T) {
	in := []byte{1, 0, 254, 255, 0, 128}
	out, err := PCM(WAV(in))
	if err != nil || !bytes.Equal(in, out) {
		t.Fatalf("got %v, %v", out, err)
	}
	if d := Duration(make([]byte, BytesPerSecond*3/2)); d != 1500*time.Millisecond {
		t.Fatalf("duration = %s", d)
	}
}

func TestParse(t *testing.T) {
	body := func(extra, audio string) []byte {
		return []byte(fmt.Sprintf(`{%s"messages":[{"role":"user","content":[%s]}]}`, extra, audio))
	}
	pcm := fmt.Sprintf(`{"type":"input_audio","input_audio":{"format":"pcm16","data":%q}}`, base64.StdEncoding.EncodeToString([]byte{1, 0}))
	r, err := Parse(body("", pcm), nil)
	if err != nil || r.Language != "" || r.Session != nil || len(r.PCM) != 2 {
		t.Fatalf("plain request: %+v, %v", r, err)
	}
	// The host's translation may drop the extra fields; the client's request keeps them.
	r, err = Parse(body("", pcm), body(`"language":"de","keyterms":["Prism"],"voice_session":{"id":"a","seq":3,"final":true},`, pcm))
	if err != nil || r.Language != "de" || len(r.Keyterms) != 1 || r.Session == nil || *r.Session != (Session{ID: "a", Seq: 3, Final: true}) {
		t.Fatalf("session request: %+v, %v", r, err)
	}
	if _, err = Parse(body(`"voice_session":{"id":"a","seq":0},`, ""), nil); err != nil {
		t.Fatalf("a session may open without audio: %v", err)
	}
	for name, bad := range map[string][]byte{
		"no audio":       body("", ""),
		"no session id":  body(`"voice_session":{"seq":0},`, pcm),
		"no session seq": body(`"voice_session":{"id":"a"},`, pcm),
		"bad language":   body(`"language":"de&x=1",`, pcm),
	} {
		var refused *Error
		if _, err := Parse(bad, nil); !errors.As(err, &refused) || refused.StatusCode() != 400 {
			t.Errorf("%s: %v is not a client error", name, err)
		}
	}
}
