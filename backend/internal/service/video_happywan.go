package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/util/errordetail"
	"github.com/gin-gonic/gin"
)

const happyWanCreatePath = "/api/v1/services/aigc/video-generation/video-synthesis"
const happyWanTasksPath = "/api/v1/tasks"
const happyWanPollInterval = 15 * time.Second

var happyWanTaskID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func IsHappyWanModel(model string) bool {
	switch model {
	case "happywan", "happywan-prime", "happywan-prime-us":
		return true
	}
	return false
}

func ValidateHappyWanSpec(seconds int, resolution string) error {
	if seconds < 2 || seconds > 45 {
		return videoError(422, "unsupported_duration", fmt.Sprintf("HappyWan seconds=%d; expected an integer from 2 to 45", seconds))
	}
	switch resolution {
	case "480p", "720p", "1080p":
		return nil
	}
	return videoError(422, "unsupported_spec", fmt.Sprintf("HappyWan resolution=%q; expected 480p, 720p or 1080p", resolution))
}

func managedVideoTaskID(protocol, id string) bool {
	if protocol == VideoProtocolHappyWan {
		return happyWanTaskID.MatchString(id)
	}
	return legacyTaskPattern.MatchString(id)
}

func (s *OpenAIGatewayService) managedVideoParams(r *OpenAIVideoRequest, model, operation, protocol string) (map[string]any, []videoReferenceInput, error) {
	if protocol != VideoProtocolHappyWan {
		return s.legacyParams(r, model, operation)
	}
	if !IsHappyWanModel(model) {
		return nil, nil, videoError(422, "unsupported_spec", fmt.Sprintf("Model %q is not a HappyWan model", model))
	}
	fields, err := legacyFields(r, protocol)
	if err != nil {
		return nil, nil, err
	}
	if err = r.ValidateVideoReferences(protocol, operation); err != nil {
		return nil, nil, err
	}
	if err = ValidateHappyWanSpec(r.Seconds, r.Resolution); err != nil {
		return nil, nil, err
	}
	if (fields["seconds"] != "" && fields["duration"] != "" && fields["seconds"] != fields["duration"]) ||
		(fields["size"] != "" && videoRequestResolution(fields["size"]) != r.Resolution) {
		return nil, nil, videoError(422, "unsupported_spec", "Conflicting video duration or resolution fields")
	}
	mode := "auto"
	if r.VideoBillingOperation() != VideoOperationText {
		mode = "reference"
	}
	params := map[string]any{"duration": r.Seconds, "resolution": strings.ToUpper(r.Resolution), "reference_task_type": mode, "output_format": "mp4"}
	if ratio := fields["aspect_ratio"]; ratio != "" {
		switch ratio {
		case "adaptive", "16:9", "9:16", "1:1", "4:3", "3:4", "21:9":
			params["ratio"] = ratio
		default:
			return nil, nil, videoError(422, "unsupported_spec", fmt.Sprintf("Unsupported HappyWan aspect_ratio=%q", ratio))
		}
	}
	if format := fields["output_format"]; format != "" && format != "video/mp4" && format != "mp4" {
		return nil, nil, videoError(422, "unsupported_parameter", "HappyWan supports MP4 output through this endpoint")
	}
	if audio, exists := fields["generate_audio"]; exists {
		if audio != "true" && audio != "false" {
			return nil, nil, videoError(400, "invalid_request_error", "generate_audio must be true or false")
		}
		params["audio"] = audio == "true"
	}
	images, videos := 0, 0
	for i, item := range r.legacyReferences {
		switch item.Type {
		case "text":
			if utf8.RuneCountInString(item.Text) > 25000 {
				return nil, nil, videoError(422, "unsupported_parameter", "HappyWan prompt exceeds 25000 characters")
			}
			continue
		case "image_url":
			images++
		case "video_url":
			videos++
		default:
			return nil, nil, videoError(422, "unsupported_parameter", fmt.Sprintf("HappyWan metadata.content[%d] does not support %s", i, item.Type))
		}
		if media := item.mediaURL(); media.ReferenceID == "" && !strings.HasPrefix(media.URL, "https://") {
			return nil, nil, videoError(422, "invalid_video_reference", fmt.Sprintf("HappyWan metadata.content[%d] requires a public HTTPS URL or an uploaded video reference_id", i))
		}
	}
	if videos > 10 || images+len(r.legacyImages) > videoReferenceMaxCount {
		return nil, nil, videoError(422, "invalid_video_reference", fmt.Sprintf("HappyWan allows at most %d reference images and 10 reference videos; received %d images and %d videos", videoReferenceMaxCount, images+len(r.legacyImages), videos))
	}
	if utf8.RuneCountInString(r.Prompt) > 25000 {
		return nil, nil, videoError(422, "unsupported_parameter", "HappyWan prompt exceeds 25000 characters")
	}
	for i, image := range r.legacyImages {
		if min(image.width, image.height) < 240 || max(image.width, image.height) > 8000 || max(image.width, image.height) > 8*min(image.width, image.height) {
			return nil, nil, videoError(422, "invalid_video_reference", fmt.Sprintf("HappyWan image %d is %dx%d; each side must be 240..8000 pixels and aspect ratio at most 8:1", i+1, image.width, image.height))
		}
	}
	params["content"] = []map[string]any{{"type": "text", "text": r.Prompt}}
	if len(r.legacyReferences) > 0 {
		params["content"] = r.legacyReferences
	}
	return params, r.legacyImages, nil
}

type happyWanMedia struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

type happyWanInput struct {
	Prompt string          `json:"prompt,omitempty"`
	Media  []happyWanMedia `json:"media,omitempty"`
}

func happyWanBody(model string, params map[string]any) ([]byte, error) {
	raw, err := json.Marshal(params["content"])
	if err != nil {
		return nil, err
	}
	var items []videoReferenceContent
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	var input happyWanInput
	for _, item := range items {
		if item.Type == "text" {
			input.Prompt = item.Text
		} else {
			media := item.mediaURL()
			if media == nil || media.URL == "" {
				return nil, videoError(422, "invalid_video_reference", "HappyWan reference URL is missing")
			}
			input.Media = append(input.Media, happyWanMedia{Type: item.Role, URL: media.URL})
		}
	}
	delete(params, "content")
	return json.Marshal(map[string]any{"model": model, "input": input, "parameters": params})
}

type happyWanUsage struct {
	OutputSeconds float64 `json:"output_video_duration"`
	Resolution    int     `json:"SR"`
	VideoCount    int     `json:"video_count"`
}

func happyWanStatus(status string) string {
	switch status {
	case "PENDING":
		return "queued"
	case "RUNNING":
		return "processing"
	case "SUCCEEDED":
		return "succeeded"
	case "FAILED":
		return "failed"
	case "CANCELED":
		return "canceled"
	}
	return ""
}

func setHappyWanPollHint(c *gin.Context) {
	now := time.Now()
	wait := videoPollWaitMS(videoPollRetryAt(c.Writer.Header().Get("Retry-After"), now), now)
	if wait < happyWanPollInterval.Milliseconds() {
		wait = happyWanPollInterval.Milliseconds()
	}
	contractFor(c).NextPollAfterMS = wait
	c.Header("Retry-After", strconv.FormatInt(1+(wait-1)/1000, 10))
}

func happyWanErrorBody(raw, request []byte, key string) []byte {
	var parsed struct{ Input happyWanInput }
	_ = json.Unmarshal(request, &parsed)
	s := string(raw)
	for _, value := range append([]string{key, parsed.Input.Prompt}, happyWanURLs(parsed.Input.Media)...) {
		if value != "" {
			escaped, _ := json.Marshal(value)
			s = strings.ReplaceAll(s, string(escaped[1:len(escaped)-1]), "[redacted]")
			s = strings.ReplaceAll(s, value, "[redacted]")
		}
	}
	return errordetail.Body([]byte(s))
}

func happyWanURLs(media []happyWanMedia) []string {
	urls := make([]string, 0, len(media))
	for _, ref := range media {
		urls = append(urls, ref.URL)
	}
	return urls
}

func (s *OpenAIGatewayService) happyWanRequest(ctx context.Context, account *Account, model, id string, body []byte, cancel bool) (*legacyVideoTask, error) {
	base, err := s.validateUpstreamBaseURL(account.GetOpenAIBaseURL())
	u, parseErr := url.Parse(base)
	if err != nil || parseErr != nil || u.Scheme != "https" || !strings.HasSuffix(strings.ToLower(u.Hostname()), ".maas.aliyuncs.com") || strings.Count(u.Hostname(), ".") != 4 || (u.Port() != "" && u.Port() != "443") || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		e := videoError(503, "video_configuration_error", "HappyWan requires the HTTPS workspace endpoint host, without an API path").(*videoProtocolError)
		e.notDispatched = true
		return nil, e
	}
	apiKey := account.GetOpenAIApiKey()
	if apiKey == "" {
		e := videoError(503, "video_configuration_error", "HappyWan account is missing api_key").(*videoProtocolError)
		e.notDispatched = true
		return nil, e
	}
	verb := http.MethodPost
	u.Path = happyWanCreatePath
	if id != "" {
		if !managedVideoTaskID(VideoProtocolHappyWan, id) {
			return nil, videoError(400, "invalid_request_error", "Invalid HappyWan task ID")
		}
		verb, u.Path = http.MethodGet, happyWanTasksPath+"/"+id
		if cancel {
			verb, u.Path = http.MethodPost, u.Path+"/cancel"
		}
	}
	ctx = WithHTTPUpstreamRedirectsDisabled(WithHTTPUpstreamProfile(ctx, HTTPUpstreamProfileOpenAI))
	req, err := http.NewRequestWithContext(ctx, verb, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.GetBody = nil
	account.ApplyHeaderOverrides(req.Header)
	req.Header.Del("Idempotency-Key")
	req.Header.Del("X-Idempotency-Key")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	if id == "" {
		req.Header.Set("X-DashScope-Async", "enable")
		req.Header.Set("Content-Type", "application/json")
	}
	proxy := ""
	if account.Proxy != nil {
		proxy = account.Proxy.URL()
	}
	resp, err := s.httpUpstream.Do(req, proxy, account.ID, account.Concurrency)
	if err != nil {
		status := 502
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			status = 504
		}
		return nil, videoError(status, "video_upstream_error", "Send HappyWan request: "+safeVideoError(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10+1))
	var reply struct {
		Output struct {
			TaskID  string `json:"task_id"`
			Status  string `json:"task_status"`
			URL     string `json:"video_url"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"output"`
		Usage     *happyWanUsage `json:"usage"`
		Code      string         `json:"code"`
		Message   string         `json:"message"`
		RequestID string         `json:"request_id"`
	}
	decodeErr := json.Unmarshal(raw, &reply)
	requestID := errordetail.Text(firstNonEmptyString(reply.RequestID, errordetail.RequestID(resp.Header)))
	retry := resp.Header.Get("Retry-After")
	failure := func(status int, code string, detail []byte, rejected bool) *videoProtocolError {
		e := videoUpstreamError(status, code, resp.StatusCode, resp.Header, happyWanErrorBody(detail, body, apiKey)).(*videoProtocolError)
		e.rejected = rejected
		if requestID != "" {
			e.diagnostic["upstream_request_id"] = requestID
		}
		if !videoPollRetryAt(retry, time.Now()).IsZero() {
			e.diagnostic["retry_after"] = retry
		}
		return e
	}
	var task *legacyVideoTask
	if happyWanTaskID.MatchString(reply.Output.TaskID) {
		status := happyWanStatus(reply.Output.Status)
		final := status == "succeeded" || status == "failed" || status == "canceled"
		task = &legacyVideoTask{ID: reply.Output.TaskID, Model: model, Status: status, Final: &final, VideoURL: reply.Output.URL, UpstreamRequestID: requestID, RetryAfter: retry, HappyWanUsage: reply.Usage}
		if status == "failed" {
			task.RawError = happyWanErrorBody(sepJSON(map[string]string{"code": reply.Output.Code, "message": reply.Output.Message}), body, apiKey)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || reply.Code != "" {
		status := resp.StatusCode
		if status < 400 || status >= 500 {
			status = 502
		}
		if cancel && (reply.Code == "InvalidTaskStatus" || reply.Code == "InvalidTaskOperation" || reply.Code == "InvalidOperation" || resp.StatusCode == 409) {
			status = 409
		}
		return task, failure(status, "video_upstream_error", raw, resp.StatusCode >= 400 && resp.StatusCode < 500 || reply.Code != "" && task == nil && resp.StatusCode < 500)
	}
	if readErr != nil || len(raw) > 256<<10 || decodeErr != nil {
		detail := firstNonEmptyString(safeVideoError(readErr), safeVideoError(decodeErr), "response exceeds 256 KiB")
		return task, failure(502, "video_protocol_error", sepJSON(map[string]string{"message": "Read HappyWan task receipt: " + detail}), false)
	}
	if id != "" && reply.Output.Status == "UNKNOWN" {
		raw := sepJSON(map[string]string{"code": firstNonEmptyString(reply.Output.Code, "UNKNOWN"), "message": firstNonEmptyString(reply.Output.Message, "HappyWan could not confirm this task; it may have expired"), "request_id": requestID})
		return nil, failure(404, "video_task_unobserved", raw, true)
	}
	if task == nil || task.Status == "" || (id != "" && task.ID != id) || (cancel && task.Status != "canceled") {
		detail := fmt.Sprintf("HappyWan receipt does not confirm the operation: task ID=%q, task status=%q", reply.Output.TaskID, reply.Output.Status)
		return task, failure(502, "video_protocol_error", sepJSON(map[string]string{"message": detail}), false)
	}
	return task, nil
}

func happyWanSettledCost(b *VideoBillingSnapshot, u *happyWanUsage) (CostBreakdown, int, error) {
	if u == nil {
		return CostBreakdown{}, 0, errors.New("HappyWan succeeded but did not return output usage")
	}
	if u.VideoCount != 1 || u.OutputSeconds <= 0 || u.OutputSeconds > 45 || math.IsNaN(u.OutputSeconds) || b.Seconds < 2 || fmt.Sprintf("%dp", u.Resolution) != b.Resolution {
		return CostBreakdown{}, 0, fmt.Errorf("HappyWan output usage cannot be billed: video_count=%d, output_video_duration=%g, SR=%d; original quote was %d seconds at %s", u.VideoCount, u.OutputSeconds, u.Resolution, b.Seconds, b.Resolution)
	}
	cost := b.Cost
	factor := u.OutputSeconds / float64(b.Seconds)
	cost.TotalCost *= factor
	cost.ActualCost *= factor
	return cost, int(math.Ceil(u.OutputSeconds)), nil
}
