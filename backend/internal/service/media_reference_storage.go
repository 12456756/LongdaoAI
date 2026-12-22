package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

const mediaReferenceLifetime = 7 * 24 * time.Hour

type mediaReferenceStorage struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
}

func newMediaReferenceStorage(cfg config.MediaReferenceStorageConfig) *mediaReferenceStorage {
	if !cfg.Enabled {
		return nil
	}
	awsCfg := aws.Config{
		Region:      "us-east-1",
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")),
	}
	client := func(endpoint string) *s3.Client {
		return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(strings.TrimRight(endpoint, "/"))
			o.UsePathStyle = true
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
			o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
		})
	}
	return &mediaReferenceStorage{client: client(cfg.Endpoint), presign: s3.NewPresignClient(client(cfg.PublicEndpoint)), bucket: cfg.Bucket}
}

func (s *OpenAIGatewayService) mediaReferences() *mediaReferenceStorage {
	s.mediaReferenceOnce.Do(func() {
		if s.cfg != nil {
			s.mediaReferenceStorage = newMediaReferenceStorage(s.cfg.MediaReferenceStorage)
		}
	})
	return s.mediaReferenceStorage
}

func (s *mediaReferenceStorage) put(ctx context.Context, key, mime string, size int64, data io.Reader) error {
	upload, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	_, err := s.client.PutObject(upload, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), Body: data,
		ContentType: aws.String(mime), ContentLength: aws.Int64(size), CacheControl: aws.String("private, no-store"),
	})
	return err
}

func (s *mediaReferenceStorage) url(ctx context.Context, key string, expires time.Time) (string, error) {
	ttl := min(time.Until(expires), mediaReferenceLifetime).Truncate(time.Second)
	if ttl < time.Second {
		return "", fmt.Errorf("reference file has expired")
	}
	request, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return request.URL, nil
}

func (s *mediaReferenceStorage) remove(ctx context.Context, key string) {
	_, _ = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
}

func (r *videoReferenceRuntime) saveReferenceObject(ctx context.Context, key *APIKey, asset string, file videoReferenceInput, now time.Time, video bool) (ref *VideoReference, err error) {
	prefix := "video-inputs/"
	if video {
		prefix = "video-files/"
	}
	objectKey := prefix + asset + file.extension
	input, err := file.open()
	if err != nil {
		return nil, err
	}
	defer input.Close()
	defer func() {
		if err != nil {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			r.objects.remove(cleanup, objectKey)
		}
	}()
	if err = r.objects.put(ctx, objectKey, file.mimeType, file.size, input); err != nil {
		return nil, fmt.Errorf("upload reference object: %w", err)
	}
	expires := now.Add(mediaReferenceLifetime)
	ref = &VideoReference{
		SchemaVersion: 1, AssetID: asset, APIKeyID: key.ID, GroupID: derefGroupID(key.GroupID),
		ObjectKey: objectKey, RelativePath: "input" + file.extension, MimeType: file.mimeType,
		ByteLength: file.size, SHA256: file.sha256, Width: file.width, Height: file.height,
		CreatedAt: now.Unix(), ExpiresAt: expires.Unix(),
	}
	if !video {
		ref.SignedURL, err = r.objects.url(ctx, objectKey, expires)
		if err != nil {
			return nil, fmt.Errorf("sign reference object: %w", err)
		}
	}
	if err = r.store.VideoSaveReference(ctx, ref); err != nil {
		return nil, fmt.Errorf("register reference object: %w", err)
	}
	return ref, nil
}

// Stage images only for the winning submission, after the stable idempotency
// fingerprint has been calculated from the original payload.
func (s *mediaReferenceStorage) stageAsyncImages(ctx context.Context, body []byte) ([]byte, error) {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if len(payload["image_urls"]) == 0 {
		return body, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var refs []string
	if err := json.Unmarshal(payload["image_urls"], &refs); err != nil {
		return nil, err
	}
	var staged []string
	done := false
	defer func() {
		if !done && len(staged) > 0 {
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer stop()
			for _, key := range staged {
				s.remove(cleanup, key)
			}
		}
	}()
	for i, ref := range refs {
		if !strings.HasPrefix(ref, "data:") {
			continue
		}
		header, content, ok := strings.Cut(strings.TrimPrefix(ref, "data:"), ";base64,")
		if !ok {
			return nil, fmt.Errorf("reference image %d is not a Base64 data URI", i+1)
		}
		blob, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil, err
		}
		key := "image-inputs/" + uuid.NewString()
		staged = append(staged, key)
		expires := time.Now().Add(mediaReferenceLifetime)
		if err := s.put(ctx, key, header, int64(len(blob)), bytes.NewReader(blob)); err != nil {
			return nil, fmt.Errorf("upload reference image %d: %w", i+1, err)
		}
		refs[i], err = s.url(ctx, key, expires)
		if err != nil {
			return nil, fmt.Errorf("sign reference image %d: %w", i+1, err)
		}
	}
	payload["image_urls"], _ = json.Marshal(refs)
	result, err := json.Marshal(payload)
	done = err == nil
	return result, err
}
