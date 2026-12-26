// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// tableDDB is an in-memory table that supports queries by user.
type tableDDB struct {
	mu    sync.Mutex
	items []map[string]types.AttributeValue
}

func attr(v types.AttributeValue) string {
	s, _ := v.(*types.AttributeValueMemberS)
	return s.Value
}

func (d *tableDDB) PutItem(
	_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options),
) (*dynamodb.PutItemOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.items = append(d.items, in.Item)
	return &dynamodb.PutItemOutput{}, nil
}

func (d *tableDDB) Query(
	_ context.Context, in *dynamodb.QueryInput, _ ...func(*dynamodb.Options),
) (*dynamodb.QueryOutput, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := &dynamodb.QueryOutput{}
	for _, it := range d.items {
		if attr(it["user"]) == attr(in.ExpressionAttributeValues[":u"]) {
			out.Items = append(out.Items, it)
		}
	}
	return out, nil
}

// saved returns the questions remembered for the test user.
func (d *tableDDB) saved() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var qs []string
	for _, it := range d.items {
		if attr(it["user"]) == "user-1" {
			qs = append(qs, attr(it["question"]))
		}
	}
	return qs
}

type fakeLambda struct {
	in  *awslambda.InvokeInput
	err error
}

func (f *fakeLambda) Invoke(
	_ context.Context, in *awslambda.InvokeInput, _ ...func(*awslambda.Options),
) (*awslambda.InvokeOutput, error) {
	f.in = in
	return &awslambda.InvokeOutput{}, f.err
}

// runJob runs the background invocation the way Lambda would.
func (f *fakeLambda) runJob(t *testing.T) {
	t.Helper()
	var ev Request
	if err := json.Unmarshal(f.in.Payload, &ev); err != nil {
		t.Fatal(err)
	}
	if _, err := handler(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
}

// withSlowClaude hangs on the first request and answers the next ones with status and body.
func withSlowClaude(t *testing.T, status int, body string) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	claudeClient.set(anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMaxRetries(0)))
	t.Cleanup(func() { claudeClient = lazy[anthropic.Client]{} })
}

func withBackground(t *testing.T) (*tableDDB, *fakeLambda) {
	t.Helper()
	db, fl := &tableDDB{}, &fakeLambda{}
	oldTable, oldName, oldBudget, oldPoll := memoryTable, functionName, claudeBudget, pollEvery
	memoryTable, functionName, claudeBudget, pollEvery = "mem", "alfred", 100*time.Millisecond, 5*time.Millisecond
	ddbClient.set(db)
	lambdaClient.set(fl)
	t.Cleanup(func() {
		memoryTable, functionName, claudeBudget, pollEvery = oldTable, oldName, oldBudget, oldPoll
		ddbClient, lambdaClient = lazy[ddbAPI]{}, lazy[lambdaAPI]{}
	})
	return db, fl
}

// say sends an intent carrying the previous response's session attributes.
func say(t *testing.T, prev Response, intent, query string) Response {
	t.Helper()
	ev := event(t, "IntentRequest", intent, map[string]string{"query": query}, nil)
	raw, _ := json.Marshal(prev.SessionAttributes)
	ev.Session.Attributes = Attributes{}
	if err := json.Unmarshal(raw, &ev.Session.Attributes); err != nil {
		t.Fatal(err)
	}
	return run(t, ev)
}

func TestSlowAnswerIsDeliveredAfterYes(t *testing.T) {
	db, fl := withBackground(t)
	withSlowClaude(t, http.StatusOK, answer("Son tres noticias."))

	r := say(t, Response{SessionAttributes: Attributes{History: []Turn{{"user", "hola"}, {"assistant", "buenas"}}}},
		"ChatIntent", "noticias")
	if said(r) != stillAsking || r.SessionAttributes.Pending == nil || *r.Response.ShouldEndSession {
		t.Fatalf("must ask to continue: %q %+v", said(r), r.SessionAttributes)
	}
	if fl.in.InvocationType != lambdatypes.InvocationTypeEvent || *fl.in.FunctionName != "alfred" {
		t.Fatalf("unexpected invocation %+v", fl.in)
	}

	// Not ready yet: ask again and keep the same job.
	again := say(t, r, "AMAZON.YesIntent", "")
	if said(again) != stillAsking || again.SessionAttributes.Pending.ID != r.SessionAttributes.Pending.ID {
		t.Fatalf("must keep waiting: %q", said(again))
	}

	// The job finishes while the user's "yes" is waiting.
	claudeBudget = 5 * time.Second
	var wg sync.WaitGroup
	wg.Go(func() { time.Sleep(30 * time.Millisecond); fl.runJob(t) })
	done := say(t, again, "AMAZON.YesIntent", "")
	wg.Wait()
	if said(done) != "Son tres noticias." || done.SessionAttributes.Pending != nil {
		t.Fatalf("said %q, pending %+v", said(done), done.SessionAttributes.Pending)
	}
	h := done.SessionAttributes.History
	if len(h) != 4 || h[2] != (Turn{"user", "noticias"}) || h[3] != (Turn{"assistant", "Son tres noticias."}) {
		t.Fatalf("history = %+v", h)
	}
	if qs := db.saved(); len(qs) != 1 || qs[0] != "noticias" {
		t.Fatalf("remembered %v, want the question once", qs)
	}
}

func TestFailedJobApologizes(t *testing.T) {
	db, fl := withBackground(t)
	withSlowClaude(t, http.StatusInternalServerError, `{"type":"error","error":{"type":"api_error","message":"boom"}}`)
	r := say(t, Response{}, "ChatIntent", "noticias")
	fl.runJob(t)
	r = say(t, r, "AMAZON.YesIntent", "")
	if said(r) != "Hubo un problema al consultar a Claude." || r.SessionAttributes.Pending != nil {
		t.Fatalf("said %q", said(r))
	}
	if len(r.SessionAttributes.History) != 0 || len(db.saved()) != 0 {
		t.Fatal("a failure must not be remembered")
	}
}

func TestLostJobGivesUp(t *testing.T) {
	withBackground(t)
	p := &Pending{ID: "x", Question: "q", Since: time.Now().Add(-time.Minute).Unix()}
	r := say(t, Response{SessionAttributes: Attributes{Pending: p}}, "AMAZON.YesIntent", "")
	if !strings.HasPrefix(said(r), "No logré terminar") || r.SessionAttributes.Pending != nil {
		t.Fatalf("said %q", said(r))
	}
}

func TestBackgroundInvocationFails(t *testing.T) {
	_, fl := withBackground(t)
	fl.err = errors.New("denied")
	withSlowClaude(t, http.StatusOK, answer("x"))
	r := say(t, Response{}, "ChatIntent", "noticias")
	if !strings.HasPrefix(said(r), "Disculpe, tardé demasiado") || r.SessionAttributes.Pending != nil {
		t.Fatalf("said %q", said(r))
	}
}

func TestYesNoAndNewQuestion(t *testing.T) {
	withBackground(t)
	pending := Response{SessionAttributes: Attributes{Pending: &Pending{ID: "x", Question: "q", Since: time.Now().Unix()}}}

	if r := say(t, pending, "AMAZON.NoIntent", ""); said(r) != "De acuerdo, señor." ||
		r.SessionAttributes.Pending != nil || *r.Response.ShouldEndSession {
		t.Errorf("no with a pending answer: %q", said(r))
	}
	if r := say(t, Response{}, "AMAZON.NoIntent", ""); !*r.Response.ShouldEndSession {
		t.Errorf("no without a pending answer must end: %q", said(r))
	}
	if r := say(t, Response{}, "AMAZON.YesIntent", ""); said(r) != "Dígame, señor." {
		t.Errorf("yes without a pending answer: %q", said(r))
	}
	withClaude(t, answer("Lima."))
	if r := say(t, pending, "ChatIntent", "capital de Perú"); said(r) != "Lima." || r.SessionAttributes.Pending != nil {
		t.Errorf("new question: %q %+v", said(r), r.SessionAttributes.Pending)
	}
}
