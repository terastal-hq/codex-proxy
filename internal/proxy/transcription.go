package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strings"

	"github.com/sortedcord/codex-proxy/internal/oauth"
)

func (p *proxy) transcription(w http.ResponseWriter, r *http.Request, creds oauth.Credentials) {
	if encoding := r.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		apiError{
			status: http.StatusUnsupportedMediaType, code: "unsupported_encoding",
			message: "send uncompressed multipart data",
		}.reject(w, r)
		return
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "multipart/form-data" {
		apiError{
			status: http.StatusUnsupportedMediaType, code: "unsupported_media_type",
			message: "send multipart/form-data",
		}.reject(w, r)
		return
	}
	if params["boundary"] == "" {
		apiError{
			status: http.StatusBadRequest, code: "invalid_request",
			message: "missing multipart boundary",
		}.reject(w, r)
		return
	}
	input := &io.LimitedReader{R: r.Body, N: maxRequestBytes + 1}
	reader := multipart.NewReader(input, params["boundary"])
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	err = copyTranscription(reader, writer)
	if err == nil {
		// Include any epilogue after the final multipart boundary in the upload limit.
		_, err = io.Copy(io.Discard, input)
	}
	if input.N == 0 {
		apiError{
			status: http.StatusRequestEntityTooLarge, code: "request_too_large",
			message: "request exceeds 16 MiB",
		}.reject(w, r)
		return
	}
	if err != nil {
		apiError{
			status: http.StatusBadRequest, code: "invalid_request",
			message: "invalid transcription request",
		}.reject(w, r)
		return
	}
	prepared := preparedRequest{body: body.Bytes(), contentType: writer.FormDataContentType(), creds: creds}
	upstream, err := url.Parse(p.cfg.Upstream)
	if err != nil {
		p.upstreamError(w, r, errors.New("invalid upstream URL"))
		return
	}
	endpoint := p.cfg.Upstream
	if strings.HasSuffix(upstream.EscapedPath(), "/codex") {
		endpoint = strings.TrimSuffix(endpoint, "/codex")
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	resp, err := p.doUpstream(ctx, r, endpoint+"/transcribe", prepared)
	if err != nil {
		p.upstreamError(w, r, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	response := newIdleReader(resp.Body, p.cfg.IdleTimeout, cancel)
	defer response.stop()
	p.forwardJSON(w, r, resp, response)
}

func copyTranscription(reader *multipart.Reader, writer *multipart.Writer) error {
	found := false
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if part.FormName() != "file" {
			if err := checkTranscriptionField(part); err != nil {
				return err
			}
			continue
		}
		if found {
			return errors.New("multiple audio files")
		}
		found = true
		ext, media := audioFormat(part)
		if media == "" {
			return errors.New("unsupported audio format")
		}
		header := textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="file"; filename="audio`+ext+`"`)
		header.Set("Content-Type", media)
		file, err := writer.CreatePart(header)
		if err != nil {
			return err
		}
		n, err := io.Copy(file, part)
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("empty audio file")
		}
	}
	if !found {
		return errors.New("missing audio file")
	}
	return writer.Close()
}

func audioFormat(part *multipart.Part) (extension, mediaType string) {
	media := part.Header.Get("Content-Type")
	if media != "" {
		parsed, _, err := mime.ParseMediaType(media)
		if err != nil {
			return "", ""
		}
		media = parsed
	}
	ext := strings.ToLower(path.Ext(part.FileName()))
	useExtension := media == "" || media == "application/octet-stream"
	for _, format := range [...]struct{ ext, media string }{
		{".wav", "audio/wav"},
		{".mp3", "audio/mpeg"},
		{".m4a", "audio/mp4"},
		{".webm", "audio/webm"},
		{".ogg", "audio/ogg"},
	} {
		if media == format.media || (useExtension && ext == format.ext) {
			return format.ext, format.media
		}
	}
	return "", ""
}

func checkTranscriptionField(part *multipart.Part) error {
	if part.FileName() != "" {
		return errors.New("unexpected file")
	}
	var want string
	switch part.FormName() {
	case "response_format":
		want = "json"
	case "stream":
		want = "false"
	case "timestamp_granularities[]":
		return errors.New("timestamps are unsupported")
	default:
		_, err := io.Copy(io.Discard, part)
		return err
	}
	value, err := io.ReadAll(io.LimitReader(part, int64(len(want)+1)))
	if err != nil {
		return err
	}
	if string(value) != want {
		return errors.New("unsupported transcription option")
	}
	return nil
}
