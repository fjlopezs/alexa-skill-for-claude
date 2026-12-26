// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// Alexa waits ~8s and that can't be extended. When Claude needs longer, the
// Lambda invokes itself in the background, Alfred asks whether to go on, and
// the answer is picked up from DynamoDB when the user says yes.

const (
	jobTimeout  = 25 * time.Second // below the Lambda timeout
	jobTTL      = time.Hour
	stillAsking = "Necesito un poco más de tiempo, señor. ¿Continúo?"
)

// Variables so tests can shorten them.
var (
	claudeBudget = 5 * time.Second // then go to the background; the rest is for speech
	pollEvery    = 250 * time.Millisecond

	functionName = os.Getenv("AWS_LAMBDA_FUNCTION_NAME")
	lambdaClient lazy[lambdaAPI]
)

type lambdaAPI interface {
	Invoke(context.Context, *awslambda.InvokeInput, ...func(*awslambda.Options)) (*awslambda.InvokeOutput, error)
}

func getLambda(ctx context.Context) (lambdaAPI, error) {
	return lambdaClient.get(ctx, func(ctx context.Context) (lambdaAPI, error) {
		cfg, err := awsConfig(ctx)
		if err != nil {
			return nil, err
		}
		return awslambda.NewFromConfig(cfg), nil
	})
}

// Pending is a question being answered in the background, kept in the session.
type Pending struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	Since    int64  `json:"since"` // unix seconds
}

// Job is the payload of the background invocation.
type Job struct {
	ID       string `json:"id"`
	Question string `json:"question"`
	User     string `json:"user"`
	Session  string `json:"session"`
	History  []Turn `json:"history,omitempty"`
}

// jobResult shares the memory table; its key never matches an Alexa user.
type jobResult struct {
	Key       string `dynamodbav:"user"`
	TS        int64  `dynamodbav:"ts"`
	Answer    string `dynamodbav:"answer"`
	Failed    bool   `dynamodbav:"failed"` // Answer is an apology, not for the history
	ExpiresAt int64  `dynamodbav:"expires_at"`
}

func jobKey(id string) string { return "job#" + id }

func canDefer() bool { return memoryTable != "" && functionName != "" }

func isTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Timeout")
}

// startJob asks Claude again from scratch in a background invocation.
func startJob(ctx context.Context, user, session, q string, history []Turn) (*Pending, error) {
	c, err := getLambda(ctx)
	if err != nil {
		return nil, err
	}
	p := &Pending{ID: rand.Text(), Question: q, Since: time.Now().Unix()}
	payload, err := json.Marshal(Request{Job: &Job{p.ID, q, user, session, history}})
	if err != nil {
		return nil, err
	}
	_, err = c.Invoke(ctx, &awslambda.InvokeInput{
		FunctionName: &functionName, InvocationType: lambdatypes.InvocationTypeEvent, Payload: payload,
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// runJob is the background invocation.
func runJob(ctx context.Context, j Job) {
	start := time.Now()
	askCtx, cancel := context.WithTimeout(ctx, jobTimeout)
	defer cancel()
	res := jobResult{Key: jobKey(j.ID), ExpiresAt: start.Add(jobTTL).Unix()}
	var err error
	res.Answer, err = askClaude(askCtx, j.Question, j.History, recall(askCtx, j.User, j.Session))
	if err != nil {
		res.Answer, res.Failed = errorPhrase(err), true
	}
	log.Printf("job done in %s failed=%v", time.Since(start).Round(time.Millisecond), res.Failed)
	if err := saveResult(ctx, res); err != nil {
		log.Printf("job save: %v", err)
	}
}

func saveResult(ctx context.Context, res jobResult) error {
	db, err := getDDB(ctx)
	if err != nil {
		return err
	}
	item, err := attributevalue.MarshalMap(res)
	if err != nil {
		return err
	}
	_, err = db.PutItem(ctx, &dynamodb.PutItemInput{TableName: aws.String(memoryTable), Item: item})
	return err
}

// loadResult returns nil while the job is still running.
func loadResult(ctx context.Context, id string) (*jobResult, error) {
	db, err := getDDB(ctx)
	if err != nil {
		return nil, err
	}
	out, err := db.Query(ctx, &dynamodb.QueryInput{
		TableName:                aws.String(memoryTable),
		KeyConditionExpression:   aws.String("#u = :u"),
		ExpressionAttributeNames: map[string]string{"#u": "user"},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":u": &types.AttributeValueMemberS{Value: jobKey(id)},
		},
		ConsistentRead: aws.Bool(true),
	})
	if err != nil || len(out.Items) == 0 {
		return nil, err
	}
	var res jobResult
	if err := attributevalue.UnmarshalMap(out.Items[0], &res); err != nil {
		return nil, err
	}
	return &res, nil
}

// askToContinue keeps the session open while the job runs.
func askToContinue(ctx context.Context, p *Pending, history []Turn) Response {
	r := speak(ctx, stillAsking, false, Attributes{History: history, Pending: p})
	r.Response.Reprompt.OutputSpeech.SSML = fixedSSML(ctx, "¿Continúo?")
	return r
}

// continueQuestion delivers the background answer once it is ready.
func continueQuestion(ctx context.Context, ev Request, attrs Attributes) Response {
	p := attrs.Pending
	if p == nil {
		return speak(ctx, "Dígame, señor.", false, attrs)
	}
	attrs.Pending = nil
	ctx, cancel := context.WithTimeout(ctx, answerBudget)
	defer cancel()
	waitCtx, stop := context.WithTimeout(ctx, claudeBudget)
	defer stop()

	res, err := loadResult(waitCtx, p.ID)
	if res == nil {
		progressive := sendProgressive(ctx, ev)
		defer func() { <-progressive }()
	}
	for res == nil {
		if err != nil && waitCtx.Err() == nil {
			log.Printf("job load: %v", err)
		}
		select {
		case <-waitCtx.Done():
			if time.Since(time.Unix(p.Since, 0)) > jobTimeout+5*time.Second {
				log.Print("job never finished")
				return speak(ctx, "No logré terminar esa respuesta, señor. ¿Puede repetir la pregunta?", false, attrs)
			}
			return askToContinue(ctx, p, attrs.History)
		case <-time.After(pollEvery):
			res, err = loadResult(waitCtx, p.ID)
		}
	}
	if res.Failed {
		return speak(ctx, res.Answer, false, attrs)
	}
	return deliver(ctx, ev, p.Question, res.Answer, attrs)
}
