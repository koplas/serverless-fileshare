package fileshare

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/aws/aws-lambda-go/events"
)

type lambdaResponseWriter struct {
	header http.Header
	body   strings.Builder
	status int
}

func (w *lambdaResponseWriter) Header() http.Header { return w.header }
func (w *lambdaResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *lambdaResponseWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

// HandleFunctionURL adapts the same net/http API used by local mode to Lambda's
// buffered Function URL event. Responses never contain file contents.
func (s *Server) HandleFunctionURL(ctx context.Context, event events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	response := &lambdaResponseWriter{header: make(http.Header)}
	var body io.Reader = strings.NewReader(event.Body)
	if event.IsBase64Encoded {
		body = base64.NewDecoder(base64.StdEncoding, body)
	}
	path := event.RawPath
	if path == "" {
		path = event.RequestContext.HTTP.Path
	}
	u, err := url.ParseRequestURI(path)
	if err != nil || !strings.HasPrefix(path, "/") {
		writeJSON(response, http.StatusBadRequest, struct {
			Error string `json:"error"`
		}{"Invalid request path"})
	} else {
		u.RawQuery = event.RawQueryString
		request := &http.Request{
			Method: event.RequestContext.HTTP.Method, URL: u, Header: make(http.Header, len(event.Headers)),
			Body: io.NopCloser(body), Host: event.RequestContext.DomainName,
		}
		for name, value := range event.Headers {
			request.Header.Set(name, value)
		}
		s.ServeHTTP(response, request.WithContext(ctx))
	}
	headers := make(map[string]string, len(response.header))
	for name, values := range response.header {
		headers[name] = strings.Join(values, ",")
	}
	return events.LambdaFunctionURLResponse{StatusCode: response.status, Headers: headers, Body: response.body.String()}, nil
}
