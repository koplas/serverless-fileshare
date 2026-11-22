package fileshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	scheduletypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
)

const fileLifetime = 90 * 24 * time.Hour

type schedulerAPI interface {
	CreateSchedule(context.Context, *scheduler.CreateScheduleInput, ...func(*scheduler.Options)) (*scheduler.CreateScheduleOutput, error)
}

type cleanupConfig struct {
	group       string
	functionARN string
	roleARN     string
	dlqARN      string
}

type completionRecord struct {
	CompletedAt time.Time `json:"completedAt"`
}

type internalEvent struct {
	Source      string     `json:"source"`
	Key         string     `json:"key"`
	CompletedAt *time.Time `json:"completedAt,omitempty"`
}

func validFileKey(key string) bool {
	return strings.HasPrefix(key, "files/") && validToken(strings.TrimPrefix(key, "files/"))
}

func (s *Server) readCompletion(ctx context.Context, key string) (*completionRecord, error) {
	out, err := s.store.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	limited := &io.LimitedReader{R: out.Body, N: 4097}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	var record completionRecord
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF || limited.N == 0 || record.CompletedAt.IsZero() || record.CompletedAt.After(s.now().Add(5*time.Minute)) {
		return nil, errors.New("invalid completion record")
	}
	return &record, nil
}

// ensureCompletion anchors retention once, independently of the immutable
// initiation session. S3 multipart LastModified is the initiation time, so a
// lifecycle expiration alone cannot implement retention after completion.
func (s *Server) ensureCompletion(ctx context.Context, key string, completedAt time.Time) error {
	if !validFileKey(key) {
		return errors.New("invalid completed object key")
	}
	token := strings.TrimPrefix(key, "files/")
	recordKey := "completed/" + token + ".json"
	record, err := s.readCompletion(ctx, recordKey)
	if err != nil {
		if !isCode(err, "NoSuchKey", "NotFound", "404") {
			return err
		}
		record = &completionRecord{CompletedAt: completedAt.UTC().Truncate(time.Second)}
		body, err := json.Marshal(record)
		if err != nil {
			return err
		}
		_, saveErr := s.store.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &s.bucket, Key: &recordKey, Body: bytes.NewReader(body), ContentLength: aws.Int64(int64(len(body))),
			ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*"),
		})
		if saveErr != nil {
			// Reconcile both conditional races and successful writes whose
			// response was lost without ever refreshing the completion time.
			record, err = s.readCompletion(ctx, recordKey)
			if err != nil {
				return saveErr
			}
		}
	}
	deadline := record.CompletedAt.Add(fileLifetime)
	if !s.now().Before(deadline) {
		if err := s.deleteFile(ctx, key); err != nil {
			return err
		}
		return failure(http.StatusGone, "File expired")
	}
	payload, err := json.Marshal(internalEvent{Source: "fileshare.cleanup", Key: key})
	if err != nil {
		return err
	}
	_, err = s.schedules.CreateSchedule(ctx, &scheduler.CreateScheduleInput{
		Name: aws.String("file-" + token), GroupName: &s.cleanup.group,
		ScheduleExpression:         aws.String("at(" + deadline.UTC().Format("2006-01-02T15:04:05") + ")"),
		ScheduleExpressionTimezone: aws.String("UTC"),
		FlexibleTimeWindow:         &scheduletypes.FlexibleTimeWindow{Mode: scheduletypes.FlexibleTimeWindowModeOff},
		ActionAfterCompletion:      scheduletypes.ActionAfterCompletionDelete, State: scheduletypes.ScheduleStateEnabled,
		Target: &scheduletypes.Target{
			Arn: &s.cleanup.functionARN, RoleArn: &s.cleanup.roleARN, Input: aws.String(string(payload)),
			DeadLetterConfig: &scheduletypes.DeadLetterConfig{Arn: &s.cleanup.dlqARN},
			RetryPolicy:      &scheduletypes.RetryPolicy{MaximumEventAgeInSeconds: aws.Int32(86400), MaximumRetryAttempts: aws.Int32(185)},
		},
	})
	if isCode(err, "ConflictException") {
		return nil
	}
	return err
}

func (s *Server) deleteFile(ctx context.Context, key string) error {
	_, err := s.store.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return err
}

// HandleLambda dispatches privileged service events separately from HTTP. A
// public HTTP request cannot supply these top-level Lambda invocation fields.
func (s *Server) HandleLambda(ctx context.Context, payload json.RawMessage) (any, error) {
	var envelope struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return nil, errors.New("Invalid invocation payload")
	}
	if envelope.Source == "fileshare.cleanup" || envelope.Source == "fileshare.created" {
		decoder := json.NewDecoder(bytes.NewReader(payload))
		decoder.DisallowUnknownFields()
		var event internalEvent
		if decoder.Decode(&event) != nil || !validFileKey(event.Key) {
			return nil, errors.New("Invalid internal event")
		}
		if event.Source == "fileshare.cleanup" {
			if event.CompletedAt != nil {
				return nil, errors.New("Invalid cleanup event")
			}
			if err := s.deleteFile(ctx, event.Key); err != nil {
				return nil, errors.New("Cleanup storage operation failed")
			}
			return nil, nil
		}
		if event.CompletedAt == nil || event.CompletedAt.IsZero() || event.CompletedAt.After(s.now().Add(5*time.Minute)) {
			return nil, errors.New("Invalid creation event timestamp")
		}
		exists, _, err := s.objectExists(ctx, event.Key)
		if err != nil {
			logServiceFailure(err)
			return nil, errors.New("Creation event storage operation failed")
		}
		if !exists {
			return nil, nil
		}
		if err := s.ensureCompletion(ctx, event.Key, *event.CompletedAt); err != nil {
			var expired *apiError
			if errors.As(err, &expired) && expired.status == http.StatusGone {
				return nil, nil
			}
			logServiceFailure(err)
			return nil, errors.New("Creation event scheduling failed")
		}
		return nil, nil
	}
	if envelope.Source != "" {
		return nil, errors.New("Unsupported invocation source")
	}
	var event events.LambdaFunctionURLRequest
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil, errors.New("Invalid HTTP invocation")
	}
	return s.HandleFunctionURL(ctx, event)
}
