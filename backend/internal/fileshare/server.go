package fileshare

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const (
	defaultPartSize int64 = 32 * 1024 * 1024
	maxFileSize     int64 = 100 * 1024 * 1024 * 1024
	maxParts              = 3200
	maxBodySize           = 1024 * 1024
	sessionLifetime       = 30 * 24 * time.Hour
	presignLifetime       = 15 * time.Minute
)

type s3API interface {
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	DeleteObject(context.Context, *s3.DeleteObjectInput, ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	CreateMultipartUpload(context.Context, *s3.CreateMultipartUploadInput, ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	ListParts(context.Context, *s3.ListPartsInput, ...func(*s3.Options)) (*s3.ListPartsOutput, error)
	CompleteMultipartUpload(context.Context, *s3.CompleteMultipartUploadInput, ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(context.Context, *s3.AbortMultipartUploadInput, ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

type presigner interface {
	PresignUploadPart(context.Context, *s3.UploadPartInput, ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
	PresignGetObject(context.Context, *s3.GetObjectInput, ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// Browser redirects cannot supply signed SDK-only headers. Keep hoisting enabled
// for downloads while upload-part signatures bind the checksum header.
var browserDownloadSigner = v4.NewSigner(func(options *v4.SignerOptions) {
	options.DisableURIPathEscaping = true
})

// Server serves the management API and public download redirects. File contents
// travel directly between the browser and S3, never through this server.
type Server struct {
	store        s3API
	signer       presigner
	bucket       string
	passwordHash [sha256.Size]byte
	now          func() time.Time
	partSize     int64
	schedules    schedulerAPI
	cleanup      cleanupConfig
}

type fileMetadata struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	LastModified int64  `json:"lastModified"`
}

type session struct {
	fileMetadata
	UploadID   string    `json:"uploadId"`
	ShareToken string    `json:"shareToken"`
	Key        string    `json:"key"`
	PartSize   int64     `json:"partSize"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type sessionResponse struct {
	fileMetadata
	PartSize  int64     `json:"partSize"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
	Completed bool      `json:"completed"`
	URL       string    `json:"url,omitempty"`
}

type receipt struct {
	Number   int32  `json:"number"`
	ETag     string `json:"etag"`
	Checksum string `json:"checksum"`
}

type uploadedPart struct {
	receipt
	Size int64 `json:"size"`
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string { return e.message }

func failure(status int, message string) error { return &apiError{status, message} }

func newServer(store s3API, signer presigner, bucket string, passwordHash [sha256.Size]byte, now func() time.Time, partSize int64) *Server {
	return &Server{store: store, signer: signer, bucket: bucket, passwordHash: passwordHash, now: now, partSize: partSize}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	var err error
	if strings.HasPrefix(r.URL.Path, "/api/") {
		provided := sha256.Sum256([]byte(r.Header.Get("X-Upload-Password")))
		if r.Header.Get("X-Upload-Password") == "" || subtle.ConstantTimeCompare(provided[:], s.passwordHash[:]) != 1 {
			err = failure(http.StatusUnauthorized, "Invalid upload password")
		} else {
			err = s.routeAPI(w, r)
		}
	} else if strings.HasPrefix(r.URL.Path, "/d/") && r.Method == http.MethodGet {
		err = s.download(w, r)
	} else {
		err = failure(http.StatusNotFound, "Not found")
	}
	if err != nil {
		status, message := http.StatusBadGateway, "Storage service unavailable; retry the request"
		var e *apiError
		if errors.As(err, &e) {
			status, message = e.status, e.message
		} else {
			logServiceFailure(err)
		}
		writeJSON(w, status, struct {
			Error string `json:"error"`
		}{message})
	}
}

func (s *Server) routeAPI(w http.ResponseWriter, r *http.Request) error {
	if r.URL.Path == "/api/uploads" && r.Method == http.MethodPost {
		return s.initiate(w, r)
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/uploads/")
	if path == r.URL.Path {
		return failure(http.StatusNotFound, "Not found")
	}
	id, action, hasAction := strings.Cut(path, "/")
	if !validID(id) {
		return failure(http.StatusBadRequest, "Invalid upload id")
	}
	switch {
	case !hasAction && r.Method == http.MethodGet:
		return s.status(w, r, id)
	case !hasAction && r.Method == http.MethodDelete:
		return s.abort(w, r, id)
	case action == "sign" && r.Method == http.MethodPost:
		return s.sign(w, r, id)
	case action == "complete" && r.Method == http.MethodPost:
		return s.complete(w, r, id)
	default:
		return failure(http.StatusNotFound, "Not found")
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, out any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return failure(http.StatusBadRequest, "Invalid JSON body")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return failure(http.StatusBadRequest, "Invalid JSON body")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func validToken(token string) bool {
	if len(token) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil && len(b) == 32
}

func validChecksum(checksum string) bool {
	if len(checksum) != 44 {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(checksum)
	return err == nil && len(b) == sha256.Size
}

func validateMetadata(m fileMetadata) error {
	if !validID(m.ID) {
		return failure(http.StatusBadRequest, "Invalid upload id")
	}
	if m.Size > maxFileSize {
		return failure(http.StatusRequestEntityTooLarge, "File exceeds 100 GiB")
	}
	if m.Size < 0 || m.LastModified < 0 || m.LastModified > 9007199254740991 {
		return failure(http.StatusBadRequest, "Invalid file metadata")
	}
	if m.Name == "" || len(m.Name) > 1024 || !utf8.ValidString(m.Name) || strings.IndexFunc(m.Name, unicode.IsControl) >= 0 {
		return failure(http.StatusBadRequest, "Invalid filename")
	}
	return nil
}

func (s *Server) load(ctx context.Context, id string) (*session, error) {
	out, err := s.store.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: aws.String("sessions/" + id + ".json")})
	if err != nil {
		if isCode(err, "NoSuchKey", "NotFound", "404") {
			return nil, failure(http.StatusNotFound, "Upload not found")
		}
		return nil, err
	}
	defer out.Body.Close()
	var sess session
	dec := json.NewDecoder(io.LimitReader(out.Body, 16*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&sess); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF || sess.ID != id || validateMetadata(sess.fileMetadata) != nil || !validToken(sess.ShareToken) || sess.Key != "files/"+sess.ShareToken || sess.PartSize <= 0 || sess.PartSize != s.partSize || sess.CreatedAt.IsZero() || !sess.ExpiresAt.Equal(sess.CreatedAt.Add(sessionLifetime)) || (sess.Size > 0 && sess.UploadID == "") {
		return nil, errors.New("invalid stored session")
	}
	return &sess, nil
}

func isCode(err error, codes ...string) bool {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return false
	}
	for _, code := range codes {
		if api.ErrorCode() == code {
			return true
		}
	}
	return false
}

func (s *Server) objectExists(ctx context.Context, key string) (bool, *s3.HeadObjectOutput, error) {
	out, err := s.store.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err == nil {
		return true, out, nil
	}
	if isCode(err, "NoSuchKey", "NotFound", "404") {
		return false, nil, nil
	}
	return false, nil, err
}

func (s *Server) active(ctx context.Context, sess *session) error {
	if !s.now().Before(sess.ExpiresAt) {
		return failure(http.StatusGone, "Upload expired")
	}
	exists, _, err := s.objectExists(ctx, "sessions/"+sess.ID+".aborted")
	if err != nil {
		return err
	}
	if exists {
		return failure(http.StatusGone, "Upload aborted")
	}
	return nil
}

func (s *Server) completed(ctx context.Context, sess *session) (bool, error) {
	exists, head, err := s.objectExists(ctx, sess.Key)
	if err != nil || !exists {
		return false, err
	}
	if head.ContentLength == nil || *head.ContentLength != sess.Size {
		return false, failure(http.StatusConflict, "Completed object size does not match the session")
	}
	return true, nil
}

func responseFor(sess *session, done bool) sessionResponse {
	out := sessionResponse{fileMetadata: sess.fileMetadata, PartSize: sess.PartSize, CreatedAt: sess.CreatedAt, ExpiresAt: sess.ExpiresAt, Completed: done}
	if done {
		out.URL = "/d/" + sess.ShareToken
	}
	return out
}

func (s *Server) initiate(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Size         *int64 `json:"size"`
		LastModified *int64 `json:"lastModified"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return err
	}
	if body.Size == nil || body.LastModified == nil {
		return failure(http.StatusBadRequest, "All file metadata fields are required")
	}
	metadata := fileMetadata{ID: body.ID, Name: body.Name, Size: *body.Size, LastModified: *body.LastModified}
	if err := validateMetadata(metadata); err != nil {
		return err
	}
	existing, err := s.load(r.Context(), metadata.ID)
	if err == nil {
		return s.initiatedResponse(w, r, existing, metadata)
	}
	var api *apiError
	if !errors.As(err, &api) || api.status != http.StatusNotFound {
		return err
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	token := base64.RawURLEncoding.EncodeToString(random[:])
	created := s.now().UTC().Truncate(time.Second)
	sess := &session{fileMetadata: metadata, ShareToken: token, Key: "files/" + token, PartSize: s.partSize, CreatedAt: created, ExpiresAt: created.Add(sessionLifetime)}
	if sess.Size > 0 {
		out, err := s.store.CreateMultipartUpload(r.Context(), &s3.CreateMultipartUploadInput{
			Bucket: &s.bucket, Key: &sess.Key, ContentType: aws.String("application/octet-stream"),
			ContentDisposition: aws.String(contentDisposition(sess.Name)), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		})
		if err != nil {
			return err
		}
		if aws.ToString(out.UploadId) == "" {
			return errors.New("missing multipart upload id")
		}
		sess.UploadID = *out.UploadId
	}
	encodedSession, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	_, saveErr := s.store.PutObject(r.Context(), &s3.PutObjectInput{
		Bucket: &s.bucket, Key: aws.String("sessions/" + sess.ID + ".json"), Body: bytes.NewReader(encodedSession),
		ContentLength: aws.Int64(int64(len(encodedSession))), ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*"),
	})
	if saveErr != nil {
		winner, loadErr := s.load(r.Context(), metadata.ID)
		if loadErr != nil {
			// A failed write can have committed. Do not abort its MPU unless a
			// subsequent read proves that no stored session references it.
			var missing *apiError
			if errors.As(loadErr, &missing) && missing.status == http.StatusNotFound {
				s.cleanupMultipart(r.Context(), sess)
			}
			return saveErr
		}
		if winner.Key != sess.Key {
			s.cleanupMultipart(r.Context(), sess)
		}
		return s.initiatedResponse(w, r, winner, metadata)
	}
	return s.initiatedResponse(w, r, sess, metadata)
}

func (s *Server) cleanupMultipart(ctx context.Context, sess *session) {
	if sess.UploadID == "" {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_, _ = s.store.AbortMultipartUpload(cleanup, &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID})
}

func (s *Server) initiatedResponse(w http.ResponseWriter, r *http.Request, sess *session, metadata fileMetadata) error {
	if sess.fileMetadata != metadata {
		return failure(http.StatusConflict, "Upload id belongs to a different file")
	}
	if err := s.active(r.Context(), sess); err != nil {
		return err
	}
	done, err := s.completed(r.Context(), sess)
	if err != nil {
		return err
	}
	if !done && sess.Size > 0 {
		// Detect an externally aborted or lifecycle-removed MPU on initiation retries.
		_, err = s.store.ListParts(r.Context(), &s3.ListPartsInput{Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID, MaxParts: aws.Int32(1)})
		if err != nil {
			if !isCode(err, "NoSuchUpload") {
				return err
			}
			done, err = s.completed(r.Context(), sess)
			if err != nil {
				return err
			}
			if !done {
				return failure(http.StatusGone, "Upload aborted or expired")
			}
		}
	}
	if done {
		if err := s.ensureCompletion(r.Context(), sess.Key, s.now()); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, responseFor(sess, done))
	return nil
}

func (s *Server) multipartError(ctx context.Context, sess *session, err error) error {
	if isCode(err, "NoSuchUpload") {
		done, headErr := s.completed(ctx, sess)
		if headErr != nil {
			return headErr
		}
		if done {
			return failure(http.StatusConflict, "Upload is already completed; refresh its status")
		}
		return failure(http.StatusGone, "Upload aborted or expired")
	}
	if isCode(err, "InvalidPart", "InvalidPartOrder", "EntityTooSmall", "BadDigest", "ConditionalRequestConflict", "PreconditionFailed") {
		return failure(http.StatusConflict, "Upload parts changed; refresh its status")
	}
	return err
}

func expectedPartCount(sess *session) int32 {
	if sess.Size == 0 {
		return 0
	}
	return int32((sess.Size + sess.PartSize - 1) / sess.PartSize)
}

func expectedPartSize(sess *session, number int32) int64 {
	if number < 1 || number > expectedPartCount(sess) {
		return 0
	}
	remaining := sess.Size - int64(number-1)*sess.PartSize
	if remaining < sess.PartSize {
		return remaining
	}
	return sess.PartSize
}

func (s *Server) listParts(ctx context.Context, sess *session) ([]uploadedPart, error) {
	parts := make([]uploadedPart, 0)
	if sess.Size == 0 {
		return parts, nil
	}
	var marker *string
	var last int32
	for {
		out, err := s.store.ListParts(ctx, &s3.ListPartsInput{Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID, PartNumberMarker: marker, MaxParts: aws.Int32(1000)})
		if err != nil {
			return nil, err
		}
		for _, part := range out.Parts {
			number := aws.ToInt32(part.PartNumber)
			size := aws.ToInt64(part.Size)
			checksum, etag := aws.ToString(part.ChecksumSHA256), aws.ToString(part.ETag)
			if number <= last || len(parts) >= maxParts || size != expectedPartSize(sess, number) || size <= 0 || !validChecksum(checksum) || !validETag(etag) {
				return nil, failure(http.StatusConflict, "Stored upload parts do not match the session")
			}
			parts = append(parts, uploadedPart{receipt: receipt{Number: number, ETag: etag, Checksum: checksum}, Size: size})
			last = number
		}
		if !aws.ToBool(out.IsTruncated) {
			return parts, nil
		}
		next := aws.ToString(out.NextPartNumberMarker)
		n, parseErr := strconv.ParseInt(next, 10, 32)
		if parseErr != nil || n <= 0 || n != int64(last) || (marker != nil && next == *marker) {
			return nil, errors.New("invalid multipart pagination")
		}
		marker = aws.String(next)
	}
}

func (s *Server) status(w http.ResponseWriter, r *http.Request, id string) error {
	sess, err := s.load(r.Context(), id)
	if err != nil {
		return err
	}
	if err := s.active(r.Context(), sess); err != nil {
		return err
	}
	done, err := s.completed(r.Context(), sess)
	if err != nil {
		return err
	}
	parts := make([]uploadedPart, 0)
	if !done {
		parts, err = s.listParts(r.Context(), sess)
		if err != nil {
			if isCode(err, "NoSuchUpload") {
				done, err = s.completed(r.Context(), sess)
				if err != nil {
					return err
				}
				if !done {
					return failure(http.StatusGone, "Upload aborted or expired")
				}
				parts = make([]uploadedPart, 0)
			} else {
				return err
			}
		}
	}
	if done {
		if err := s.ensureCompletion(r.Context(), sess.Key, s.now()); err != nil {
			return err
		}
	}
	writeJSON(w, http.StatusOK, struct {
		sessionResponse
		Parts []uploadedPart `json:"parts"`
	}{responseFor(sess, done), parts})
	return nil
}

func (s *Server) sign(w http.ResponseWriter, r *http.Request, id string) error {
	var body struct {
		Parts []struct {
			Number   int32  `json:"number"`
			Checksum string `json:"checksum"`
		} `json:"parts"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return err
	}
	if len(body.Parts) == 0 || len(body.Parts) > 16 {
		return failure(http.StatusBadRequest, "Sign between 1 and 16 parts per request")
	}
	sess, err := s.load(r.Context(), id)
	if err != nil {
		return err
	}
	if err := s.active(r.Context(), sess); err != nil {
		return err
	}
	done, err := s.completed(r.Context(), sess)
	if err != nil {
		return err
	}
	if done {
		return failure(http.StatusConflict, "Upload is already completed")
	}
	seen := make(map[int32]bool, len(body.Parts))
	for _, p := range body.Parts {
		if expectedPartSize(sess, p.Number) == 0 || !validChecksum(p.Checksum) || seen[p.Number] {
			return failure(http.StatusBadRequest, "Invalid or duplicate upload part")
		}
		seen[p.Number] = true
	}
	// Refuse to issue capabilities for an MPU known to have been aborted.
	_, err = s.store.ListParts(r.Context(), &s3.ListPartsInput{Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID, MaxParts: aws.Int32(1)})
	if err != nil {
		return s.multipartError(r.Context(), sess, err)
	}
	type signedPart struct {
		Number  int32             `json:"number"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	parts := make([]signedPart, 0, len(body.Parts))
	for _, p := range body.Parts {
		out, err := s.signer.PresignUploadPart(r.Context(), &s3.UploadPartInput{
			Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID, PartNumber: aws.Int32(p.Number),
			ChecksumSHA256: aws.String(p.Checksum), ContentLength: aws.Int64(expectedPartSize(sess, p.Number)),
		}, func(options *s3.PresignOptions) {
			options.Expires = presignLifetime
		})
		if err != nil {
			return err
		}
		headers := make(map[string]string, len(out.SignedHeader)+1)
		for key, values := range out.SignedHeader {
			if strings.EqualFold(key, "host") || strings.EqualFold(key, "content-length") {
				continue
			}
			headers[strings.ToLower(key)] = strings.Join(values, ",")
		}
		headers["x-amz-checksum-sha256"] = p.Checksum
		parts = append(parts, signedPart{p.Number, out.URL, headers})
	}
	writeJSON(w, http.StatusOK, struct {
		Parts []signedPart `json:"parts"`
	}{parts})
	return nil
}

func validETag(etag string) bool {
	return etag != "" && len(etag) <= 256 && strings.IndexFunc(etag, unicode.IsControl) < 0
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, id string) error {
	var body struct {
		Parts []receipt `json:"parts"`
	}
	if err := decodeBody(w, r, &body); err != nil {
		return err
	}
	if body.Parts == nil || len(body.Parts) > maxParts {
		return failure(http.StatusBadRequest, "Invalid completion parts")
	}
	sess, err := s.load(r.Context(), id)
	if err != nil {
		return err
	}
	if err := s.active(r.Context(), sess); err != nil {
		return err
	}
	if len(body.Parts) != int(expectedPartCount(sess)) {
		return failure(http.StatusConflict, "All uploaded part receipts are required")
	}
	for index, part := range body.Parts {
		if part.Number != int32(index+1) || !validChecksum(part.Checksum) || !validETag(part.ETag) {
			return failure(http.StatusBadRequest, "Invalid completion part receipts")
		}
	}
	done, err := s.completed(r.Context(), sess)
	if err != nil {
		return err
	}
	if !done {
		if sess.Size == 0 {
			empty := sha256.Sum256(nil)
			_, err = s.store.PutObject(r.Context(), &s3.PutObjectInput{
				Bucket: &s.bucket, Key: &sess.Key, Body: bytes.NewReader(nil), ContentLength: aws.Int64(0),
				ContentType: aws.String("application/octet-stream"), ContentDisposition: aws.String(contentDisposition(sess.Name)),
				ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(empty[:])), IfNoneMatch: aws.String("*"),
			})
		} else {
			listed, listErr := s.listParts(r.Context(), sess)
			if listErr != nil {
				if !isCode(listErr, "NoSuchUpload") {
					return listErr
				}
				done, err = s.completed(r.Context(), sess)
				if err != nil {
					return err
				}
				if !done {
					return failure(http.StatusGone, "Upload aborted or expired")
				}
			} else {
				if len(listed) != len(body.Parts) {
					return failure(http.StatusConflict, "Upload is incomplete")
				}
				parts := make([]types.CompletedPart, len(body.Parts))
				for index, part := range body.Parts {
					if part != listed[index].receipt {
						return failure(http.StatusConflict, "Part receipts do not match stored upload parts")
					}
					parts[index] = types.CompletedPart{PartNumber: aws.Int32(part.Number), ETag: aws.String(part.ETag), ChecksumSHA256: aws.String(part.Checksum)}
				}
				_, err = s.store.CompleteMultipartUpload(r.Context(), &s3.CompleteMultipartUploadInput{
					Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID,
					MultipartUpload: &types.CompletedMultipartUpload{Parts: parts}, IfNoneMatch: aws.String("*"),
				})
			}
		}
		if err != nil {
			// Completion can succeed even when its response is lost.
			completed, headErr := s.completed(r.Context(), sess)
			if headErr != nil {
				return headErr
			}
			if !completed {
				return s.multipartError(r.Context(), sess, err)
			}
		} else if !done {
			completed, headErr := s.completed(r.Context(), sess)
			if headErr != nil {
				return headErr
			}
			if !completed {
				return errors.New("completed object not visible")
			}
		}
	}
	if err := s.ensureCompletion(r.Context(), sess.Key, s.now()); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, struct {
		URL string `json:"url"`
	}{"/d/" + sess.ShareToken})
	return nil
}

func (s *Server) abort(w http.ResponseWriter, r *http.Request, id string) error {
	sess, err := s.load(r.Context(), id)
	if err != nil {
		return err
	}
	// The immutable marker also records cancellation for zero-byte sessions,
	// which deliberately do not create multipart uploads.
	_, err = s.store.PutObject(r.Context(), &s3.PutObjectInput{
		Bucket: &s.bucket, Key: aws.String("sessions/" + id + ".aborted"), Body: bytes.NewReader(nil),
		ContentLength: aws.Int64(0), ContentType: aws.String("application/octet-stream"), IfNoneMatch: aws.String("*"),
	})
	if err != nil && !isCode(err, "PreconditionFailed", "412") {
		return err
	}
	if sess.UploadID != "" {
		_, err = s.store.AbortMultipartUpload(r.Context(), &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &sess.Key, UploadId: &sess.UploadID})
		if err != nil && !isCode(err, "NoSuchUpload") {
			return err
		}
	}
	writeJSON(w, http.StatusOK, struct {
		Aborted bool `json:"aborted"`
	}{true})
	return nil
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) error {
	token := strings.TrimPrefix(r.URL.Path, "/d/")
	if !validToken(token) {
		return failure(http.StatusNotFound, "Not found")
	}
	key := "files/" + token
	exists, _, err := s.objectExists(r.Context(), key)
	if err != nil {
		return err
	}
	if !exists {
		return failure(http.StatusNotFound, "Not found")
	}
	out, err := s.signer.PresignGetObject(r.Context(), &s3.GetObjectInput{
		Bucket: &s.bucket, Key: &key, ResponseContentType: aws.String("application/octet-stream"),
	}, func(options *s3.PresignOptions) {
		options.Expires = presignLifetime
		options.Presigner = browserDownloadSigner
	})
	if err != nil {
		return err
	}
	w.Header().Set("Location", out.URL)
	w.WriteHeader(http.StatusFound)
	return nil
}

func contentDisposition(name string) string {
	// QueryEscape uses '+' for spaces; RFC 5987 requires percent-encoded UTF-8.
	encoded := strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
	return "attachment; filename=\"download\"; filename*=UTF-8''" + encoded
}

func logServiceFailure(err error) {
	service, operation, code := "unknown", "unknown", "unknown"
	var op *smithy.OperationError
	if errors.As(err, &op) {
		service, operation = op.ServiceID, op.OperationName
	}
	var api smithy.APIError
	if errors.As(err, &api) {
		code = api.ErrorCode()
	}
	// Never log err.Error(): SDK messages can contain keys or presigned URLs.
	slog.Error("AWS operation failed", "service", service, "operation", operation, "code", code)
}
