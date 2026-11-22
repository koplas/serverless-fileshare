package fileshare

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	scheduletypes "github.com/aws/aws-sdk-go-v2/service/scheduler/types"
)

type fakeScheduler struct {
	mu      sync.Mutex
	created map[string]*scheduler.CreateScheduleInput
	calls   int
	failure error
}

func (f *fakeScheduler) CreateSchedule(_ context.Context, input *scheduler.CreateScheduleInput, _ ...func(*scheduler.Options)) (*scheduler.CreateScheduleOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.failure != nil {
		return nil, f.failure
	}
	name := aws.ToString(input.Name)
	if _, found := f.created[name]; found {
		return nil, s3Error("ConflictException")
	}
	f.created[name] = input
	return &scheduler.CreateScheduleOutput{}, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, input *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, aws.ToString(input.Key))
	return &s3.DeleteObjectOutput{}, nil
}

func TestSchedulingFailureCanRecoverWithoutExtendingRetention(t *testing.T) {
	s, store, _ := testServer()
	sess := initiateTest(t, s, 5)
	receipts := fillParts(store, sess)
	schedules := s.schedules.(*fakeScheduler)
	schedules.failure = errors.New("private scheduler details containing a capability")
	body := receiptsBody(t, receipts)
	w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", body)
	if w.Code != 502 || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "/d/") {
		t.Fatalf("failed schedule leaked a success link or details: %d %s", w.Code, w.Body)
	}
	key := "completed/" + sess.ShareToken + ".json"
	before := append([]byte(nil), store.objects[key].data...)
	if len(before) == 0 {
		t.Fatal("completion time was not persisted before scheduling")
	}
	s.now = func() time.Time { return testTime.Add(24 * time.Hour) }
	schedules.failure = nil
	w = authorized(s, http.MethodGet, "/api/uploads/"+testID, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"completed":true`) {
		t.Fatalf("status failed to recover scheduling: %d %s", w.Code, w.Body)
	}
	w = authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", body)
	if w.Code != 200 {
		t.Fatalf("completion retry rejected schedule conflict: %d %s", w.Code, w.Body)
	}
	if !bytes.Equal(before, store.objects[key].data) {
		t.Fatal("retry extended immutable completion timestamp")
	}
	input := schedules.created["file-"+sess.ShareToken]
	want := "at(" + testTime.Add(fileLifetime).Format("2006-01-02T15:04:05") + ")"
	if input == nil || aws.ToString(input.ScheduleExpression) != want || aws.ToString(input.GroupName) != "cleanup" || aws.ToString(input.ScheduleExpressionTimezone) != "UTC" {
		t.Fatalf("incorrect completion schedule: %#v", input)
	}
	if input.FlexibleTimeWindow.Mode != scheduletypes.FlexibleTimeWindowModeOff || input.ActionAfterCompletion != scheduletypes.ActionAfterCompletionDelete || input.State != scheduletypes.ScheduleStateEnabled {
		t.Fatal("schedule must be one-shot and delete itself")
	}
	if aws.ToInt32(input.Target.RetryPolicy.MaximumEventAgeInSeconds) != 86400 || aws.ToInt32(input.Target.RetryPolicy.MaximumRetryAttempts) != 185 || aws.ToString(input.Target.DeadLetterConfig.Arn) != s.cleanup.dlqARN {
		t.Fatal("missing schedule retry/DLQ settings")
	}
	var event internalEvent
	if err := json.Unmarshal([]byte(aws.ToString(input.Target.Input)), &event); err != nil {
		t.Fatal(err)
	}
	if event.Source != "fileshare.cleanup" || event.Key != sess.Key {
		t.Fatal("incorrect cleanup invocation")
	}
}

func TestCreationEventsAnchorCompletionAndSkipDeletedObjects(t *testing.T) {
	s, store, _ := testServer()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	key := "files/" + token
	completedAt := testTime.Add(-48 * time.Hour)
	event := internalEvent{Source: "fileshare.created", Key: key, CompletedAt: &completedAt}
	invoke := func() error {
		body, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.HandleLambda(context.Background(), body)
		return err
	}
	if err := invoke(); err != nil {
		t.Fatal(err)
	}
	schedules := s.schedules.(*fakeScheduler)
	if schedules.calls != 0 || len(store.objects) != 0 {
		t.Fatal("creation event resurrected a missing object")
	}
	store.objects[key] = fakeObject{size: 12}
	if err := invoke(); err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), store.objects["completed/"+token+".json"].data...)
	later := testTime.Add(-time.Hour)
	event.CompletedAt = &later
	if err := invoke(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, store.objects["completed/"+token+".json"].data) {
		t.Fatal("duplicate creation event refreshed completion time")
	}
	if got := aws.ToString(schedules.created["file-"+token].ScheduleExpression); got != "at("+completedAt.Add(fileLifetime).Format("2006-01-02T15:04:05")+")" {
		t.Fatalf("schedule used initiation/current time, not completion event: %s", got)
	}
	for range 2 {
		body, _ := json.Marshal(internalEvent{Source: "fileshare.cleanup", Key: key})
		if _, err := s.HandleLambda(context.Background(), body); err != nil {
			t.Fatal(err)
		}
	}
	if _, found := store.objects[key]; found {
		t.Fatal("cleanup failed to delete final object")
	}
	if err := invoke(); err != nil {
		t.Fatal(err)
	}
	if schedules.calls != 2 {
		t.Fatal("duplicate creation event recreated a deleted object's schedule")
	}
}

func TestDelayedCreationEventDeletesAlreadyExpiredFile(t *testing.T) {
	s, store, _ := testServer()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	key := "files/" + token
	store.objects[key] = fakeObject{size: 1}
	completedAt := testTime.Add(-fileLifetime)
	body, _ := json.Marshal(internalEvent{Source: "fileshare.created", Key: key, CompletedAt: &completedAt})
	if _, err := s.HandleLambda(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	if _, found := store.objects[key]; found {
		t.Fatal("expired file survived delayed creation event")
	}
	if s.schedules.(*fakeScheduler).calls != 0 {
		t.Fatal("created a schedule in the past")
	}
}

func TestPrivilegedEventsValidateInputAndCannotUseHTTP(t *testing.T) {
	s, store, _ := testServer()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	key := "files/" + token
	store.objects[key] = fakeObject{size: 1}
	for _, body := range []string{
		`{"source":"fileshare.cleanup","key":"sessions/` + testID + `.json"}`,
		`{"source":"fileshare.cleanup","key":"files/not-a-token"}`,
		`{"source":"fileshare.cleanup","key":"` + key + `","unknown":true}`,
		`{"source":"fileshare.cleanup","key":"` + key + `","completedAt":"2026-11-22T12:00:00Z"}`,
		`{"source":"fileshare.created","key":"` + key + `"}`,
		`{"source":"fileshare.created","key":"` + key + `","completedAt":"2026-11-22T12:06:00Z"}`,
		`{"source":"fileshare.unexpected","key":"` + key + `"}`,
	} {
		if _, err := s.HandleLambda(context.Background(), json.RawMessage(body)); err == nil {
			t.Errorf("invalid internal event accepted: %s", body)
		}
	}
	w := authorized(s, http.MethodPost, "/api/cleanup", `{"source":"fileshare.cleanup","key":"`+key+`"}`)
	if w.Code != 404 {
		t.Fatalf("unexpected public cleanup route: %d", w.Code)
	}
	if _, found := store.objects[key]; !found {
		t.Fatal("HTTP invocation deleted a file")
	}
}

func TestConcurrentCompletionRecordsAreImmutable(t *testing.T) {
	s, store, _ := testServer()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{10}, 32))
	key := "files/" + token
	var group sync.WaitGroup
	errors := make(chan error, 2)
	for _, completedAt := range []time.Time{testTime.Add(-time.Hour), testTime} {
		group.Add(1)
		go func(at time.Time) { defer group.Done(); errors <- s.ensureCompletion(context.Background(), key, at) }(completedAt)
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	var record completionRecord
	if err := json.Unmarshal(store.objects["completed/"+token+".json"].data, &record); err != nil {
		t.Fatal(err)
	}
	input := s.schedules.(*fakeScheduler).created["file-"+token]
	if got := aws.ToString(input.ScheduleExpression); got != "at("+record.CompletedAt.Add(fileLifetime).Format("2006-01-02T15:04:05")+")" {
		t.Fatal("racing completion generated inconsistent schedule")
	}
}
