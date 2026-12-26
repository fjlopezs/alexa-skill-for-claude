// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/polly"
	pollytypes "github.com/aws/aws-sdk-go-v2/service/polly/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Alexa only offers a few Polly voices through <voice>. Any other one is
// synthesized here, stored in S3 and played with <audio>. If that fails or
// runs out of time, Alexa's built-in voice speaks instead.

const (
	fixedTimeout = 3 * time.Second // answers may use what is left of answerBudget
	audioURLTTL  = 10 * time.Minute
	minChunk     = 40 // runes; shorter sentences are joined to the next one
	longChunk    = 80 // runes; longer sentences are also cut at commas
)

var (
	alexaVoice  = envOr("ALEXA_VOICE", "Miguel")
	pollyVoice  = os.Getenv("POLLY_VOICE") // empty: always use alexaVoice
	pollyEngine = envOr("POLLY_ENGINE", "generative")
	audioBucket = os.Getenv("AUDIO_BUCKET")

	speechClient lazy[speechAPI]
	fixedAudio   sync.Map // keys of fixed phrases known to be in S3
)

type speechAPI interface {
	synthesize(ctx context.Context, text string) ([]byte, error)
	exists(ctx context.Context, key string) bool
	store(ctx context.Context, key string, mp3 []byte) error
	url(ctx context.Context, key string) (string, error)
}

type awsSpeech struct {
	polly   *polly.Client
	s3      *s3.Client
	presign *s3.PresignClient
}

func getSpeech(ctx context.Context) (speechAPI, error) {
	return speechClient.get(ctx, func(ctx context.Context) (speechAPI, error) {
		cfg, err := awsConfig(ctx)
		if err != nil {
			return nil, err
		}
		c := s3.NewFromConfig(cfg)
		return &awsSpeech{newPolly(cfg), c, s3.NewPresignClient(c)}, nil
	})
}

// newPolly uses HTTP/1.1: Polly refuses parallel requests on a new HTTP/2
// connection, and the SDK can't retry them.
func newPolly(cfg aws.Config) *polly.Client {
	return polly.NewFromConfig(cfg, func(o *polly.Options) {
		o.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
			t.Protocols = new(http.Protocols)
			t.Protocols.SetHTTP1(true)
		})
	})
}

// synthesize returns MPEG-2 mono at 48 kbps and 24 kHz, as <audio> requires.
func (a *awsSpeech) synthesize(ctx context.Context, text string) ([]byte, error) {
	out, err := a.polly.SynthesizeSpeech(ctx, &polly.SynthesizeSpeechInput{
		Engine:       pollytypes.Engine(pollyEngine),
		VoiceId:      pollytypes.VoiceId(pollyVoice),
		OutputFormat: pollytypes.OutputFormatMp3,
		SampleRate:   aws.String("24000"),
		Text:         aws.String(text),
	})
	if err != nil {
		return nil, err
	}
	defer out.AudioStream.Close()
	return io.ReadAll(out.AudioStream)
}

func (a *awsSpeech) exists(ctx context.Context, key string) bool {
	_, err := a.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &audioBucket, Key: &key})
	return err == nil
}

func (a *awsSpeech) store(ctx context.Context, key string, mp3 []byte) error {
	_, err := a.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &audioBucket, Key: &key, Body: bytes.NewReader(mp3), ContentType: aws.String("audio/mpeg"),
	})
	return err
}

func (a *awsSpeech) url(ctx context.Context, key string) (string, error) {
	req, err := a.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &audioBucket, Key: &key},
		s3.WithPresignExpires(audioURLTTL))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// ssml wraps text in Alexa's built-in voice, deep and slow.
func ssml(text string) string {
	return `<speak><voice name="` + html.EscapeString(alexaVoice) + `"><prosody pitch="x-low" rate="90%">` +
		html.EscapeString(text) + `</prosody></voice></speak>`
}

// fixedSSML voices one of Alfred's own phrases; its audio is reused.
func fixedSSML(ctx context.Context, text string) string {
	sum := sha256.Sum256([]byte(pollyVoice + "\x00" + pollyEngine + "\x00" + text))
	return speechSSML(ctx, text, "fixed/"+hex.EncodeToString(sum[:])+".mp3", true)
}

// answerSSML voices Claude's answer. It may be personal, so its key can't be
// guessed and the bucket deletes it after a day.
func answerSSML(ctx context.Context, text string) string {
	return speechSSML(ctx, text, "answers/"+rand.Text()+".mp3", false)
}

func speechSSML(ctx context.Context, text, key string, reuse bool) string {
	if pollyVoice == "" || audioBucket == "" {
		return ssml(text)
	}
	start := time.Now()
	u, err := audioURL(ctx, text, key, reuse)
	if err != nil {
		log.Printf("speech: using %s after %s: %v", alexaVoice, time.Since(start).Round(time.Millisecond), err)
		return ssml(text)
	}
	log.Printf("speech: %s ready in %s", pollyVoice, time.Since(start).Round(time.Millisecond))
	return `<speak><audio src="` + html.EscapeString(u) + `"/></speak>`
}

func audioURL(ctx context.Context, text, key string, reuse bool) (string, error) {
	if reuse {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fixedTimeout)
		defer cancel()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	api, err := getSpeech(ctx)
	if err != nil {
		return "", err
	}
	if reuse {
		if _, ok := fixedAudio.Load(key); ok || api.exists(ctx, key) {
			fixedAudio.Store(key, true)
			return api.url(ctx, key)
		}
	}
	mp3, err := synthesizeAll(ctx, api, text)
	if err != nil {
		return "", err
	}
	if err := api.store(ctx, key, mp3); err != nil {
		return "", err
	}
	if reuse {
		fixedAudio.Store(key, true)
	}
	return api.url(ctx, key)
}

// synthesizeAll voices sentences in parallel, which takes about half as long
// as the whole text, and joins them: constant-bitrate MP3 can be concatenated.
func synthesizeAll(ctx context.Context, api speechAPI, text string) ([]byte, error) {
	chunks := splitSentences(text)
	audio := make([][]byte, len(chunks))
	errs := make([]error, len(chunks))
	var wg sync.WaitGroup
	for i, c := range chunks {
		wg.Go(func() { audio[i], errs[i] = api.synthesize(ctx, c) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	for i := range audio {
		audio[i] = stripID3(audio[i])
	}
	return bytes.Join(audio, nil), nil
}

// splitSentences cuts text after sentence ends, and long sentences (such as
// lists) after commas, since Polly takes longer the longer the text. Short words before the period
// don't count, so abbreviations like "Sr." or "EE. UU." stay whole.
func splitSentences(text string) []string {
	var chunks []string
	var cur []string
	size := 0
	for _, w := range strings.Fields(text) {
		cur = append(cur, w)
		n := utf8.RuneCountInString(w)
		size += n + 1
		last := w[len(w)-1:]
		if size >= minChunk && n > 4 && strings.Contains(".!?", last) || size >= longChunk && strings.Contains(",;:", last) {
			chunks = append(chunks, strings.Join(cur, " "))
			cur, size = nil, 0
		}
	}
	if len(cur) > 0 {
		chunks = append(chunks, strings.Join(cur, " "))
	}
	return chunks
}

// stripID3 drops the leading ID3v2 tag, which is only valid at the start of a file.
func stripID3(b []byte) []byte {
	if len(b) < 10 || string(b[:3]) != "ID3" {
		return b
	}
	size := 10 + int(b[6])<<21 + int(b[7])<<14 + int(b[8])<<7 + int(b[9])
	if size > len(b) {
		return b
	}
	return b[size:]
}
