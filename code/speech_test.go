// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/xml"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSpeech struct {
	mu     sync.Mutex
	texts  []string
	stored map[string]string
	err    error
	hang   bool
}

func (f *fakeSpeech) synthesize(ctx context.Context, text string) ([]byte, error) {
	if f.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.texts = append(f.texts, text)
	return []byte("ID3\x04\x00\x00\x00\x00\x00\x02xx[" + text + "]"), f.err
}

func (f *fakeSpeech) exists(_ context.Context, key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.stored[key]
	return ok
}

func (f *fakeSpeech) store(_ context.Context, key string, mp3 []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stored[key] = string(mp3)
	return nil
}

func (f *fakeSpeech) url(_ context.Context, key string) (string, error) {
	return "https://audio.test/" + key + "?a=1&b=2", nil
}

func withSpeech(t *testing.T, f *fakeSpeech) {
	t.Helper()
	f.stored = map[string]string{}
	oldVoice, oldBucket := pollyVoice, audioBucket
	pollyVoice, audioBucket = "Andres", "bucket"
	speechClient.set(f)
	fixedAudio.Clear()
	t.Cleanup(func() {
		pollyVoice, audioBucket = oldVoice, oldBucket
		speechClient = lazy[speechAPI]{}
		fixedAudio.Clear()
	})
}

func audioSrc(t *testing.T, s string) string {
	t.Helper()
	var doc struct {
		Audio struct {
			Src string `xml:"src,attr"`
		} `xml:"audio"`
	}
	if err := xml.Unmarshal([]byte(s), &doc); err != nil {
		t.Fatalf("invalid SSML %q: %v", s, err)
	}
	return doc.Audio.Src
}

func TestHandlerAnswersWithPollyVoice(t *testing.T) {
	f := &fakeSpeech{}
	withSpeech(t, f)
	withClaude(t, answer("En 1783."))
	r := run(t, event(t, "IntentRequest", "CuandoIntent", map[string]string{"query": "nació Bolívar"}, nil))

	src := audioSrc(t, r.Response.OutputSpeech.SSML)
	key, _, _ := strings.Cut(strings.TrimPrefix(src, "https://audio.test/"), "?")
	if !strings.HasPrefix(key, "answers/") || !strings.HasSuffix(src, "?a=1&b=2") {
		t.Fatalf("src = %q", src)
	}
	if f.stored[key] != "[En 1783.]" {
		t.Fatalf("stored %q", f.stored[key])
	}
	if src := audioSrc(t, r.Response.Reprompt.OutputSpeech.SSML); !strings.Contains(src, "/fixed/") {
		t.Fatalf("reprompt src = %q", src)
	}
}

func TestFixedPhrasesAreSynthesizedOnce(t *testing.T) {
	f := &fakeSpeech{}
	withSpeech(t, f)
	first := fixedSSML(t.Context(), "Dígame, señor.")
	fixedAudio.Clear() // new Lambda environment, same bucket
	if second := fixedSSML(t.Context(), "Dígame, señor."); second != first || len(f.texts) != 1 {
		t.Fatalf("synthesized %d times: %q, %q", len(f.texts), first, second)
	}
	pollyVoice = "Pedro"
	if fixedSSML(t.Context(), "Dígame, señor.") == first {
		t.Fatal("changing the voice must not reuse the old audio")
	}
}

func TestSpeechFallsBackToAlexaVoice(t *testing.T) {
	withSpeech(t, &fakeSpeech{err: errors.New("boom")})
	if got := answerSSML(t.Context(), "hola"); got != ssml("hola") {
		t.Errorf("error: %q", got)
	}
	withSpeech(t, &fakeSpeech{hang: true})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := answerSSML(ctx, "hola"); got != ssml("hola") {
		t.Errorf("timeout: %q", got)
	}
	audioBucket = ""
	if got := answerSSML(t.Context(), "hola"); got != ssml("hola") {
		t.Errorf("no bucket: %q", got)
	}
}

func TestSplitSentences(t *testing.T) {
	cases := map[string][]string{
		"En 1783.": {"En 1783."},
		"Sí, señor. Mañana estará despejado en toda la ciudad. No necesitará paraguas.": {
			"Sí, señor. Mañana estará despejado en toda la ciudad.", "No necesitará paraguas."},
		"El presidente de los actuales EE. UU. vive en la capital con el Sr. Pérez.": {
			"El presidente de los actuales EE. UU. vive en la capital con el Sr. Pérez."},
		"Los libros son la piedra filosofal, la cámara secreta, el prisionero de Azkaban, el cáliz de fuego, y otros más.": {
			"Los libros son la piedra filosofal, la cámara secreta, el prisionero de Azkaban,", "el cáliz de fuego, y otros más."},
		"": nil,
	}
	for in, want := range cases {
		if got := splitSentences(in); !slices.Equal(got, want) {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestStripID3KeepsOtherData(t *testing.T) {
	for _, in := range []string{"", "\xff\xf3audio-frames", "ID3\x04\x00\x00\x00\x00\x7f\x7ftruncated"} {
		if got := string(stripID3([]byte(in))); got != in {
			t.Errorf("%q became %q", in, got)
		}
	}
}
