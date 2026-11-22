package fileshare

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/scheduler"
	"github.com/aws/smithy-go"
)

const testID = "0123456789abcdef0123456789abcdef"
const testPassword = "a long private password"

var testTime = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

type fakeObject struct {
	data        []byte
	size        int64
	contentType string
	disposition string
}

type fakeUpload struct {
	key         string
	parts       []types.Part
	disposition string
}

type fakeS3 struct {
	mu                   sync.Mutex
	objects              map[string]fakeObject
	uploads              map[string]*fakeUpload
	createCalls          int
	abortCalls           int
	completeCalls        int
	listCalls            int
	filePuts             int
	createBarrier        chan struct{}
	completeResponseLost bool
	sessionResponseLost  bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{objects: make(map[string]fakeObject), uploads: make(map[string]*fakeUpload)}
}

func s3Error(code string) error {
	return &smithy.GenericAPIError{Code: code, Message: "private upstream details"}
}

func (f *fakeS3) GetObject(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, found := f.objects[aws.ToString(input.Key)]
	if !found {
		return nil, s3Error("NoSuchKey")
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(obj.data)), ContentLength: aws.Int64(obj.size)}, nil
}

func (f *fakeS3) PutObject(_ context.Context, input *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, err := io.ReadAll(input.Body)
	if err != nil {
		return nil, err
	}
	if input.ContentLength == nil || *input.ContentLength != int64(len(data)) {
		return nil, errors.New("incorrect content length")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := aws.ToString(input.Key)
	if aws.ToString(input.IfNoneMatch) != "*" {
		return nil, errors.New("missing conditional create")
	}
	if _, found := f.objects[key]; found {
		return nil, s3Error("PreconditionFailed")
	}
	f.objects[key] = fakeObject{data: data, size: int64(len(data)), contentType: aws.ToString(input.ContentType), disposition: aws.ToString(input.ContentDisposition)}
	if strings.HasPrefix(key, "files/") {
		f.filePuts++
		empty := sha256.Sum256(nil)
		if len(data) != 0 || aws.ToString(input.ChecksumSHA256) != base64.StdEncoding.EncodeToString(empty[:]) {
			return nil, errors.New("invalid zero object checksum")
		}
	}
	if f.sessionResponseLost && strings.HasSuffix(key, ".json") {
		return nil, errors.New("lost session write response")
	}
	return &s3.PutObjectOutput{}, nil
}

func (f *fakeS3) HeadObject(_ context.Context, input *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, found := f.objects[aws.ToString(input.Key)]
	if !found {
		return nil, s3Error("NotFound")
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(obj.size), ContentType: aws.String(obj.contentType), ContentDisposition: aws.String(obj.disposition)}, nil
}

func (f *fakeS3) CreateMultipartUpload(_ context.Context, input *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	f.mu.Lock()
	f.createCalls++
	id := fmt.Sprint(f.createCalls)
	f.uploads[id] = &fakeUpload{key: aws.ToString(input.Key), disposition: aws.ToString(input.ContentDisposition)}
	barrier := f.createBarrier
	if barrier != nil && f.createCalls == 2 {
		close(barrier)
	}
	f.mu.Unlock()
	if barrier != nil {
		<-barrier
	}
	if input.ChecksumAlgorithm != types.ChecksumAlgorithmSha256 {
		return nil, errors.New("missing checksum algorithm")
	}
	return &s3.CreateMultipartUploadOutput{UploadId: &id}, nil
}

func (f *fakeS3) ListParts(_ context.Context, input *s3.ListPartsInput, _ ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	upload, found := f.uploads[aws.ToString(input.UploadId)]
	if !found || upload.key != aws.ToString(input.Key) {
		return nil, s3Error("NoSuchUpload")
	}
	marker, _ := strconv.Atoi(aws.ToString(input.PartNumberMarker))
	limit := int(aws.ToInt32(input.MaxParts))
	if limit <= 0 {
		limit = 1000
	}
	parts := make([]types.Part, 0)
	for _, part := range upload.parts {
		if int(aws.ToInt32(part.PartNumber)) > marker {
			parts = append(parts, part)
		}
	}
	sort.Slice(parts, func(a, b int) bool { return aws.ToInt32(parts[a].PartNumber) < aws.ToInt32(parts[b].PartNumber) })
	out := &s3.ListPartsOutput{Parts: parts, IsTruncated: aws.Bool(false)}
	if len(parts) > limit {
		out.Parts = parts[:limit]
		out.IsTruncated = aws.Bool(true)
		out.NextPartNumberMarker = aws.String(strconv.Itoa(int(aws.ToInt32(out.Parts[limit-1].PartNumber))))
	}
	return out, nil
}

func (f *fakeS3) CompleteMultipartUpload(_ context.Context, input *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls++
	id, key := aws.ToString(input.UploadId), aws.ToString(input.Key)
	upload, found := f.uploads[id]
	if !found {
		return nil, s3Error("NoSuchUpload")
	}
	if aws.ToString(input.IfNoneMatch) != "*" {
		return nil, errors.New("missing completion conditional create")
	}
	if _, found := f.objects[key]; found {
		return nil, s3Error("PreconditionFailed")
	}
	var size int64
	if len(input.MultipartUpload.Parts) != len(upload.parts) {
		return nil, s3Error("InvalidPart")
	}
	for index, part := range input.MultipartUpload.Parts {
		actual := upload.parts[index]
		if aws.ToInt32(part.PartNumber) != aws.ToInt32(actual.PartNumber) || aws.ToString(part.ETag) != aws.ToString(actual.ETag) || aws.ToString(part.ChecksumSHA256) != aws.ToString(actual.ChecksumSHA256) {
			return nil, s3Error("InvalidPart")
		}
		size += aws.ToInt64(actual.Size)
	}
	f.objects[key] = fakeObject{size: size, contentType: "application/octet-stream", disposition: upload.disposition}
	delete(f.uploads, id)
	if f.completeResponseLost {
		return nil, errors.New("lost completion response containing https://private-capability")
	}
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (f *fakeS3) AbortMultipartUpload(_ context.Context, input *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.abortCalls++
	id := aws.ToString(input.UploadId)
	if _, found := f.uploads[id]; !found {
		return nil, s3Error("NoSuchUpload")
	}
	delete(f.uploads, id)
	return &s3.AbortMultipartUploadOutput{}, nil
}

type fakePresigner struct {
	uploads []*s3.UploadPartInput
	expires time.Duration
}

func (f *fakePresigner) PresignUploadPart(_ context.Context, input *s3.UploadPartInput, options ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	var opts s3.PresignOptions
	for _, option := range options {
		option(&opts)
	}
	f.uploads = append(f.uploads, input)
	f.expires = opts.Expires
	return &v4.PresignedHTTPRequest{URL: "https://storage.invalid/private-upload", SignedHeader: http.Header{
		"Host": {"storage.invalid"}, "Content-Length": {strconv.FormatInt(*input.ContentLength, 10)}, "X-Amz-Checksum-Sha256": {*input.ChecksumSHA256},
	}}, nil
}

func (f *fakePresigner) PresignGetObject(_ context.Context, _ *s3.GetObjectInput, options ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	var opts s3.PresignOptions
	for _, option := range options {
		option(&opts)
	}
	f.expires = opts.Expires
	return &v4.PresignedHTTPRequest{URL: "https://storage.invalid/private-download"}, nil
}

func testServer() (*Server, *fakeS3, *fakePresigner) {
	store, signer := newFakeS3(), &fakePresigner{}
	server := newServer(store, signer, "data-bucket", sha256.Sum256([]byte(testPassword)), func() time.Time { return testTime }, 4)
	server.schedules = &fakeScheduler{created: make(map[string]*scheduler.CreateScheduleInput)}
	server.cleanup = cleanupConfig{group: "cleanup", functionARN: "arn:aws:lambda:eu-central-1:123456789012:function:fileshare", roleARN: "arn:aws:iam::123456789012:role/cleanup", dlqARN: "arn:aws:sqs:eu-central-1:123456789012:cleanup"}
	return server, store, signer
}

func request(s *Server, method, path, body, password string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if password != "" {
		r.Header.Set("X-Upload-Password", password)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func authorized(s *Server, method, path, body string) *httptest.ResponseRecorder {
	return request(s, method, path, body, testPassword)
}

func initiateTest(t *testing.T, s *Server, size int64) *session {
	t.Helper()
	w := authorized(s, http.MethodPost, "/api/uploads", fmt.Sprintf(`{"id":%q,"name":"a test ä.txt","size":%d,"lastModified":1234}`, testID, size))
	if w.Code != http.StatusOK {
		t.Fatalf("initiate: %d %s", w.Code, w.Body.String())
	}
	sess, err := s.load(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func fillParts(store *fakeS3, sess *session) []receipt {
	store.mu.Lock()
	defer store.mu.Unlock()
	parts := make([]types.Part, expectedPartCount(sess))
	receipts := make([]receipt, len(parts))
	for index := range parts {
		number := int32(index + 1)
		sum := sha256.Sum256([]byte(strconv.Itoa(index)))
		receipts[index] = receipt{Number: number, ETag: fmt.Sprintf(`"etag-%d"`, number), Checksum: base64.StdEncoding.EncodeToString(sum[:])}
		parts[index] = types.Part{PartNumber: aws.Int32(number), ETag: aws.String(receipts[index].ETag), ChecksumSHA256: aws.String(receipts[index].Checksum), Size: aws.Int64(expectedPartSize(sess, number))}
	}
	store.uploads[sess.UploadID].parts = parts
	return receipts
}

func receiptsBody(t *testing.T, parts []receipt) string {
	t.Helper()
	body, err := json.Marshal(struct {
		Parts []receipt `json:"parts"`
	}{parts})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestAuthenticationAndPublicDownloads(t *testing.T) {
	s, _, _ := testServer()
	for _, password := range []string{"", "wrong", testPassword + " "} {
		for _, path := range []string{"/api/uploads", "/api/uploads/" + testID, "/api/unknown"} {
			w := request(s, http.MethodGet, path, "", password)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s: %d", path, w.Code)
			}
			if strings.Contains(w.Body.String(), password) && password != "" {
				t.Error("password leaked in error")
			}
		}
	}
	for _, token := range []string{"invalid", strings.Repeat("a", 43)} {
		w := request(s, http.MethodGet, "/d/"+token, "", "")
		if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"Not found\"}\n" {
			t.Errorf("public missing response: %d %s", w.Code, w.Body)
		}
	}
}

func TestInitiationValidation(t *testing.T) {
	valid := fmt.Sprintf(`{"id":%q,"name":"file","size":0,"lastModified":0}`, testID)
	cases := []struct {
		name, body string
		status     int
	}{
		{"unknown", strings.TrimSuffix(valid, "}") + `,"extra":true}`, 400},
		{"trailing", valid + ` {}`, 400},
		{"malformed", `{`, 400},
		{"fractional", strings.Replace(valid, `"size":0`, `"size":0.5`, 1), 400},
		{"negative", strings.Replace(valid, `"size":0`, `"size":-1`, 1), 400},
		{"oversized", strings.Replace(valid, `"size":0`, `"size":107374182401`, 1), 413},
		{"missing size", fmt.Sprintf(`{"id":%q,"name":"file","lastModified":0}`, testID), 400},
		{"missing mtime", fmt.Sprintf(`{"id":%q,"name":"file","size":0}`, testID), 400},
		{"null size", strings.Replace(valid, `"size":0`, `"size":null`, 1), 400},
		{"bad id", strings.Replace(valid, testID, strings.ToUpper(testID), 1), 400},
		{"control filename", strings.Replace(valid, `"name":"file"`, `"name":"file\nname"`, 1), 400},
		{"large body", strings.Repeat(" ", maxBodySize) + valid, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, store, _ := testServer()
			w := authorized(s, http.MethodPost, "/api/uploads", tc.body)
			if w.Code != tc.status {
				t.Fatalf("status %d want %d: %s", w.Code, tc.status, w.Body)
			}
			if store.createCalls != 0 || len(store.objects) != 0 {
				t.Fatal("invalid request mutated storage")
			}
		})
	}
}

func TestInitiationIsImmutableAndIdempotent(t *testing.T) {
	s, store, _ := testServer()
	store.sessionResponseLost = true
	sess := initiateTest(t, s, 5)
	before := append([]byte(nil), store.objects["sessions/"+testID+".json"].data...)
	body := fmt.Sprintf(`{"id":%q,"name":"a test ä.txt","size":5,"lastModified":1234}`, testID)
	w := authorized(s, http.MethodPost, "/api/uploads", body)
	if w.Code != 200 || store.createCalls != 1 || store.abortCalls != 0 {
		t.Fatalf("retry failed: %d creates %d aborts %d", w.Code, store.createCalls, store.abortCalls)
	}
	w = authorized(s, http.MethodPost, "/api/uploads", strings.Replace(body, `"size":5`, `"size":6`, 1))
	if w.Code != 409 {
		t.Fatalf("metadata conflict: %d", w.Code)
	}
	if !bytes.Equal(before, store.objects["sessions/"+testID+".json"].data) {
		t.Fatal("session metadata changed")
	}
	if sess.ExpiresAt.Sub(sess.CreatedAt) != sessionLifetime || sess.PartSize != 4 {
		t.Fatal("incorrect immutable session fields")
	}
}

func TestConcurrentInitiationAbortsOnlyLoser(t *testing.T) {
	s, store, _ := testServer()
	store.createBarrier = make(chan struct{})
	body := fmt.Sprintf(`{"id":%q,"name":"same","size":4,"lastModified":0}`, testID)
	results := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { results <- authorized(s, http.MethodPost, "/api/uploads", body) }()
	}
	for range 2 {
		select {
		case result := <-results:
			if result.Code != 200 {
				t.Fatalf("concurrent initiation: %d %s", result.Code, result.Body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent initiation deadlocked")
		}
	}
	if store.createCalls != 2 || store.abortCalls != 1 || len(store.uploads) != 1 {
		t.Fatalf("creates %d aborts %d uploads %d", store.createCalls, store.abortCalls, len(store.uploads))
	}
	sess, err := s.load(context.Background(), testID)
	if err != nil {
		t.Fatal(err)
	}
	if store.uploads[sess.UploadID] == nil {
		t.Fatal("winning session upload was aborted")
	}
}

func TestExpirationAndExternalMultipartAbort(t *testing.T) {
	for _, elapsed := range []time.Duration{sessionLifetime - time.Nanosecond, sessionLifetime, sessionLifetime + time.Second} {
		s, _, _ := testServer()
		initiateTest(t, s, 5)
		s.now = func() time.Time { return testTime.Add(elapsed) }
		w := authorized(s, http.MethodGet, "/api/uploads/"+testID, "")
		want := 200
		if elapsed >= sessionLifetime {
			want = 410
		}
		if w.Code != want {
			t.Errorf("elapsed %s: %d want %d", elapsed, w.Code, want)
		}
	}
	s, store, _ := testServer()
	sess := initiateTest(t, s, 5)
	delete(store.uploads, sess.UploadID)
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		path, body := "/api/uploads/"+testID, ""
		if method == http.MethodPost {
			path = "/api/uploads"
			body = fmt.Sprintf(`{"id":%q,"name":"a test ä.txt","size":5,"lastModified":1234}`, testID)
		}
		if w := authorized(s, method, path, body); w.Code != 410 {
			t.Errorf("external abort: %d %s", w.Code, w.Body)
		}
	}
}

func TestSigningValidatesAndBindsPartSizeChecksum(t *testing.T) {
	s, _, signer := testServer()
	initiateTest(t, s, 5)
	sum := sha256.Sum256([]byte("part"))
	checksum := base64.StdEncoding.EncodeToString(sum[:])
	cases := []string{
		`{"parts":[]}`, `{"parts":[{"number":0,"checksum":"` + checksum + `"}]}`,
		`{"parts":[{"number":3,"checksum":"` + checksum + `"}]}`,
		`{"parts":[{"number":1,"checksum":"invalid"}]}`,
		`{"parts":[{"number":1,"checksum":"` + checksum + `"},{"number":1,"checksum":"` + checksum + `"}]}`,
		`{"parts":[{"number":1,"checksum":"` + checksum + `","extra":0}]}`,
	}
	for _, body := range cases {
		if w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/sign", body); w.Code != 400 {
			t.Errorf("invalid signing accepted: %d %s", w.Code, w.Body)
		}
	}
	w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/sign", `{"parts":[{"number":2,"checksum":"`+checksum+`"}]}`)
	if w.Code != 200 {
		t.Fatalf("sign: %d %s", w.Code, w.Body)
	}
	if len(signer.uploads) != 1 || aws.ToInt64(signer.uploads[0].ContentLength) != 1 || aws.ToString(signer.uploads[0].ChecksumSHA256) != checksum || signer.expires != presignLifetime {
		t.Fatal("incorrect signing constraints")
	}
	var response struct {
		Parts []struct {
			Headers map[string]string `json:"headers"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	headers := response.Parts[0].Headers
	if _, found := headers["content-length"]; found {
		t.Fatal("browser forbidden content-length header")
	}
	if _, found := headers["host"]; found {
		t.Fatal("browser forbidden host header")
	}
	if headers["x-amz-checksum-sha256"] != checksum {
		t.Fatal("missing browser checksum header")
	}
}

func TestMultipartPaginationAndCompletionRetry(t *testing.T) {
	s, store, _ := testServer()
	sess := initiateTest(t, s, 4*1000+1)
	receipts := fillParts(store, sess)
	before := store.listCalls
	w := authorized(s, http.MethodGet, "/api/uploads/"+testID, "")
	if w.Code != 200 {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	var status struct {
		Parts []uploadedPart `json:"parts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Parts) != 1001 || status.Parts[1000].Size != 1 || store.listCalls-before != 2 {
		t.Fatalf("pagination omitted parts: %d calls %d", len(status.Parts), store.listCalls-before)
	}
	store.completeResponseLost = true
	body := receiptsBody(t, receipts)
	for range 2 {
		w = authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", body)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "/d/"+sess.ShareToken) {
			t.Fatalf("complete retry: %d %s", w.Code, w.Body)
		}
	}
	if store.completeCalls != 1 {
		t.Fatal("completed multipart upload twice")
	}
	w = authorized(s, http.MethodGet, "/api/uploads/"+testID, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"completed":true`) || !strings.Contains(w.Body.String(), `"parts":[]`) {
		t.Fatalf("completed status: %d %s", w.Code, w.Body)
	}
}

func TestCompletionRejectsUntrustedReceiptsAndSizes(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeS3, *session, []receipt) []receipt
		status int
	}{
		{"missing receipt", func(_ *fakeS3, _ *session, r []receipt) []receipt { return r[:1] }, 409},
		{"wrong etag", func(_ *fakeS3, _ *session, r []receipt) []receipt { r[0].ETag = `"different"`; return r }, 409},
		{"wrong checksum", func(_ *fakeS3, _ *session, r []receipt) []receipt { r[0].Checksum = r[1].Checksum; return r }, 409},
		{"nonconsecutive", func(_ *fakeS3, _ *session, r []receipt) []receipt { r[1].Number = 1; return r }, 400},
		{"wrong first size", func(f *fakeS3, s *session, r []receipt) []receipt {
			f.uploads[s.UploadID].parts[0].Size = aws.Int64(5)
			return r
		}, 409},
		{"wrong final size", func(f *fakeS3, s *session, r []receipt) []receipt {
			f.uploads[s.UploadID].parts[1].Size = aws.Int64(2)
			return r
		}, 409},
		{"missing stored part", func(f *fakeS3, s *session, r []receipt) []receipt {
			f.uploads[s.UploadID].parts = f.uploads[s.UploadID].parts[:1]
			return r
		}, 409},
		{"extra stored part", func(f *fakeS3, s *session, r []receipt) []receipt {
			part := f.uploads[s.UploadID].parts[1]
			part.PartNumber = aws.Int32(3)
			f.uploads[s.UploadID].parts = append(f.uploads[s.UploadID].parts, part)
			return r
		}, 409},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, store, _ := testServer()
			sess := initiateTest(t, s, 5)
			receipts := fillParts(store, sess)
			receipts = tc.mutate(store, sess, receipts)
			w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", receiptsBody(t, receipts))
			if w.Code != tc.status || store.completeCalls != 0 {
				t.Fatalf("got %d calls %d: %s", w.Code, store.completeCalls, w.Body)
			}
		})
	}
}

func TestZeroFileCompletionAbortAndDownload(t *testing.T) {
	s, store, signer := testServer()
	sess := initiateTest(t, s, 0)
	if store.createCalls != 0 {
		t.Fatal("zero file created an MPU")
	}
	before := append([]byte(nil), store.objects["sessions/"+testID+".json"].data...)
	for range 2 {
		w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", `{"parts":[]}`)
		if w.Code != 200 {
			t.Fatalf("zero complete: %d %s", w.Code, w.Body)
		}
	}
	if store.filePuts != 1 {
		t.Fatal("zero file not created exactly once")
	}
	for range 2 {
		if w := authorized(s, http.MethodDelete, "/api/uploads/"+testID, ""); w.Code != 200 {
			t.Fatalf("abort: %d %s", w.Code, w.Body)
		}
	}
	if w := authorized(s, http.MethodGet, "/api/uploads/"+testID, ""); w.Code != 410 {
		t.Fatalf("aborted zero status: %d", w.Code)
	}
	w := request(s, http.MethodGet, "/d/"+sess.ShareToken, "", "")
	if w.Code != 302 || w.Header().Get("Location") != "https://storage.invalid/private-download" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || signer.expires != presignLifetime {
		t.Fatalf("public download: %d %v", w.Code, w.Header())
	}
	if !bytes.Equal(before, store.objects["sessions/"+testID+".json"].data) {
		t.Fatal("session changed after complete/abort")
	}
	if got := store.objects[sess.Key].disposition; !strings.Contains(got, "filename*=UTF-8''a%20test%20%C3%A4.txt") {
		t.Fatalf("unsafe or invalid filename disposition: %s", got)
	}
}

func TestAbortPreventsZeroCompletionAndPreservesCompletedMultipart(t *testing.T) {
	for _, size := range []int64{0, 5} {
		s, store, _ := testServer()
		sess := initiateTest(t, s, size)
		if size > 0 {
			receipts := fillParts(store, sess)
			if w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", receiptsBody(t, receipts)); w.Code != 200 {
				t.Fatalf("complete: %d", w.Code)
			}
		}
		if w := authorized(s, http.MethodDelete, "/api/uploads/"+testID, ""); w.Code != 200 {
			t.Fatalf("abort: %d", w.Code)
		}
		if size == 0 {
			if w := authorized(s, http.MethodPost, "/api/uploads/"+testID+"/complete", `{"parts":[]}`); w.Code != 410 {
				t.Fatalf("aborted zero completion: %d", w.Code)
			}
			if _, exists := store.objects[sess.Key]; exists {
				t.Fatal("aborted zero file was created")
			}
		} else if _, exists := store.objects[sess.Key]; !exists {
			t.Fatal("abort deleted completed file")
		}
	}
}

func TestFunctionURLAdapter(t *testing.T) {
	s, _, _ := testServer()
	body := fmt.Sprintf(`{"id":%q,"name":"lambda file","size":0,"lastModified":0}`, testID)
	event := events.LambdaFunctionURLRequest{RawPath: "/api/uploads", Body: base64.StdEncoding.EncodeToString([]byte(body)), IsBase64Encoded: true, Headers: map[string]string{"x-upload-password": testPassword}}
	event.RequestContext.HTTP.Method = http.MethodPost
	response, err := s.HandleFunctionURL(context.Background(), event)
	if err != nil || response.StatusCode != 200 || response.IsBase64Encoded {
		t.Fatalf("adapter: %#v %v", response, err)
	}
	event.Body = "not base64!"
	response, err = s.HandleFunctionURL(context.Background(), event)
	if err != nil || response.StatusCode != 400 {
		t.Fatalf("malformed adapter body: %#v %v", response, err)
	}
}

func TestRealSDKPresignBindsLengthAndChecksum(t *testing.T) {
	hash := sha256.Sum256([]byte(testPassword))
	for name, value := range map[string]string{
		"DATA_BUCKET": "data-bucket", "UPLOAD_PASSWORD_SHA256": hex.EncodeToString(hash[:]),
		"CLEANUP_SCHEDULE_GROUP": "cleanup", "CLEANUP_FUNCTION_ARN": "arn:aws:lambda:eu-central-1:123456789012:function:fileshare",
		"CLEANUP_ROLE_ARN": "arn:aws:iam::123456789012:role/cleanup", "CLEANUP_DLQ_ARN": "arn:aws:sqs:eu-central-1:123456789012:cleanup",
		"AWS_ACCESS_KEY_ID": "test-key", "AWS_SECRET_ACCESS_KEY": "test-secret", "AWS_SESSION_TOKEN": "",
		"AWS_REGION": "eu-central-1", "AWS_ENDPOINT_URL_S3": "http://localhost:9000", "S3_FORCE_PATH_STYLE": "true",
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_PROFILE": "", "AWS_CONFIG_FILE": "/dev/null", "AWS_SHARED_CREDENTIALS_FILE": "/dev/null",
	} {
		t.Setenv(name, value)
	}
	s, err := NewFromEnv(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	checksum := base64.StdEncoding.EncodeToString(hash[:])
	input := &s3.UploadPartInput{Bucket: aws.String("data-bucket"), Key: aws.String("files/token"), UploadId: aws.String("upload"), PartNumber: aws.Int32(1), ChecksumSHA256: &checksum, ContentLength: aws.Int64(defaultPartSize)}
	out, err := s.signer.PresignUploadPart(context.Background(), input, func(options *s3.PresignOptions) { options.Expires = presignLifetime })
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(out.URL)
	if err != nil {
		t.Fatal(err)
	}
	signed := u.Query().Get("X-Amz-SignedHeaders")
	if !strings.Contains(signed, "content-length") || !strings.Contains(signed, "x-amz-checksum-sha256") || out.SignedHeader.Get("X-Amz-Checksum-Sha256") != checksum {
		t.Fatalf("SDK did not bind required headers: %s %v", signed, out.SignedHeader)
	}
	if u.Path != "/data-bucket/files/token" || u.Query().Get("X-Amz-Expires") != "900" {
		t.Fatalf("incorrect local endpoint or expiry: %s", u.Path)
	}
	httpServer, _, _ := testServer()
	sess := initiateTest(t, httpServer, 0)
	if response := authorized(httpServer, http.MethodPost, "/api/uploads/"+testID+"/complete", `{"parts":[]}`); response.Code != http.StatusOK {
		t.Fatalf("prepare download: %d", response.Code)
	}
	httpServer.signer = s.signer
	response := httptest.NewRecorder()
	httpServer.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/d/"+sess.ShareToken, nil))
	if response.Code != http.StatusFound {
		t.Fatalf("download redirect: %d", response.Code)
	}
	downloadURL, err := url.Parse(response.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if headers := downloadURL.Query().Get("X-Amz-SignedHeaders"); headers != "host" {
		t.Fatalf("browser download requires unavailable headers: %s", headers)
	}
}
