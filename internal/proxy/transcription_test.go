package proxy

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
)

func transcriptionRequest(
	t *testing.T, path, filename, media string, fields map[string]string, clips ...string,
) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="file"; filename="`+filename+`"`)
	if media != "" {
		header.Set("Content-Type", media)
	}
	for _, audio := range clips {
		part, err := writer.CreatePart(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, audio); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestTranscription(t *testing.T) {
	const result = `{"text":"hello","extra":true}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RequestURI() != "/backend-api/transcribe" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer test-access" ||
			r.Header.Get("Chatgpt-Account-Id") != "test-account" ||
			r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Codex-Routing-Hint") != "" {
			t.Error("unexpected upstream credentials or metadata")
		}
		reader, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		file, err := reader.NextPart()
		if err != nil {
			t.Error(err)
			return
		}
		data, err := io.ReadAll(file)
		if err != nil || file.FormName() != "file" || file.FileName() != "audio.wav" ||
			file.Header.Get("Content-Type") != "audio/wav" || string(data) != "clip" {
			t.Error("unexpected audio part")
		}
		if _, err := reader.NextPart(); err != io.EOF {
			t.Error("unexpected extra part")
		}
		writeJSON(w, http.StatusOK, []byte(result))
	}))
	defer upstream.Close()
	p := testProxy(t, upstream)
	p.cfg.Upstream += "/backend-api/codex"
	p.cfg.APIKey = "proxy-key"
	for _, prefix := range []string{"/v1", "", "/backend-api/codex"} {
		req := transcriptionRequest(t, prefix+"/audio/transcriptions", "private.wav", "audio/wav", map[string]string{
			"model": "any", "language": "it", "prompt": "hint", "temperature": "0",
			"response_format": "json", "stream": "false", "unknown": "other",
		}, "clip")
		req.Header.Set("Authorization", "Bearer proxy-key")
		req.Header.Set("Chatgpt-Account-Id", "override")
		req.Header.Set("Cookie", "private=value")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != result {
			t.Fatalf("%s: %d %s", prefix, w.Code, w.Body)
		}
	}
}

func TestTranscriptionFormats(t *testing.T) {
	for _, tc := range []struct{ filename, media, wantName, wantMedia string }{
		{"clip", "audio/mpeg", "audio.mp3", "audio/mpeg"},
		{"clip", "audio/mp4", "audio.m4a", "audio/mp4"},
		{"clip", "audio/webm; codecs=opus", "audio.webm", "audio/webm"},
		{"clip", "audio/ogg", "audio.ogg", "audio/ogg"},
		{"clip.MP3", "application/octet-stream", "audio.mp3", "audio/mpeg"},
		{"clip.ogg", "", "audio.ogg", "audio/ogg"},
	} {
		t.Run(tc.filename+"_"+tc.media, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/transcribe" {
					t.Errorf("path %s", r.URL.Path)
				}
				file, header, err := r.FormFile("file")
				if err != nil {
					t.Error(err)
					return
				}
				defer file.Close()
				if header.Filename != tc.wantName || header.Header.Get("Content-Type") != tc.wantMedia {
					t.Errorf("unexpected part %v", header.Header)
				}
				writeJSON(w, http.StatusOK, []byte(`{"text":"ok"}`))
			}))
			defer upstream.Close()
			req := transcriptionRequest(t, "/v1/audio/transcriptions", tc.filename, tc.media, nil, "clip")
			w := httptest.NewRecorder()
			testProxy(t, upstream).ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d", w.Code)
			}
		})
	}
}

func TestTranscriptionRejectsInvalidParts(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream request") }))
	defer upstream.Close()
	p := testProxy(t, upstream)
	for _, tc := range []struct {
		name, media string
		clips       []string
		fields      map[string]string
	}{
		{"missing", "audio/wav", nil, nil},
		{"empty", "audio/wav", []string{""}, nil},
		{"multiple", "audio/wav", []string{"one", "two"}, nil},
		{"unsupported", "video/mp4", []string{"clip"}, nil},
		{"format", "audio/wav", []string{"clip"}, map[string]string{"response_format": "text"}},
		{"stream", "audio/wav", []string{"clip"}, map[string]string{"stream": "true"}},
		{"timestamps", "audio/wav", []string{"clip"}, map[string]string{"timestamp_granularities[]": "word"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := transcriptionRequest(t, "/v1/audio/transcriptions", "clip.wav", tc.media, tc.fields, tc.clips...)
			w := httptest.NewRecorder()
			p.ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d", w.Code)
			}
		})
	}
}

func TestTranscriptionUploadLimits(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected upstream request") }))
	defer upstream.Close()
	p := testProxy(t, upstream)
	const route = "/v1/audio/transcriptions"
	req := transcriptionRequest(t, route, "clip.wav", "audio/wav", nil, "clip")
	req.Header.Set("Content-Encoding", "gzip")
	large := transcriptionRequest(t, route, "clip.wav", "audio/wav", nil, strings.Repeat("x", maxRequestBytes))
	large.ContentLength = -1
	for _, tc := range []struct {
		req    *http.Request
		status int
	}{
		{req, http.StatusUnsupportedMediaType},
		{httptest.NewRequest(http.MethodPost, route, strings.NewReader("{}")), http.StatusUnsupportedMediaType},
		{large, http.StatusRequestEntityTooLarge},
		{httptest.NewRequest(http.MethodGet, route, nil), http.StatusMethodNotAllowed},
	} {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, tc.req)
		if w.Code != tc.status {
			t.Errorf("status %d, want %d", w.Code, tc.status)
		}
	}
}

func TestTranscriptionRefresh(t *testing.T) {
	type upload struct{ media, body string }
	first := make(chan upload, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			writeJSON(w, http.StatusOK, []byte(`{"access_token":"new-access","refresh_token":"new-refresh"}`))
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		got := upload{r.Header.Get("Content-Type"), string(data)}
		switch r.Header.Get("Authorization") {
		case "Bearer test-access":
			select {
			case first <- got:
			default:
				t.Error("reused rejected credentials")
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "Bearer new-access":
			select {
			case original := <-first:
				if got != original {
					t.Error("multipart changed on retry")
				}
			default:
				t.Error("missing original request")
			}
			writeJSON(w, http.StatusOK, []byte(`{"text":"ok"}`))
		default:
			t.Error("unexpected credentials")
		}
	}))
	defer upstream.Close()
	req := transcriptionRequest(t, "/v1/audio/transcriptions", "clip.wav", "audio/wav", nil, "clip")
	w := httptest.NewRecorder()
	testProxy(t, upstream).ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != `{"text":"ok"}` {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
}

func TestTranscriptionUpstreamErrors(t *testing.T) {
	const result = `{"error":"unavailable"}`
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "30")
			writeJSON(w, status, []byte(result))
		}))
		t.Cleanup(upstream.Close)
		req := transcriptionRequest(t, "/v1/audio/transcriptions", "clip.wav", "audio/wav", nil, "clip")
		w := httptest.NewRecorder()
		testProxy(t, upstream).ServeHTTP(w, req)
		if w.Code != status || w.Body.String() != result || w.Header().Get("Retry-After") != "30" {
			t.Errorf("status %d: %s", w.Code, w.Body)
		}
	}
}

type transcriptionTransport func(*http.Request) (*http.Response, error)

func (f transcriptionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	return f(req)
}

func TestTranscriptionPreservesUpstreamHost(t *testing.T) {
	p := testProxy(t, &httptest.Server{URL: "https://codex"})
	p.client.Transport = transcriptionTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://codex/transcribe" {
			t.Errorf("unexpected destination %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	req := transcriptionRequest(t, "/v1/audio/transcriptions", "clip.wav", "audio/wav", nil, "clip")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
}
