package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAsyncImageReferencesUsePrivateStorageAndPublicPresign(t *testing.T) {
	uploads := make(chan []byte, 1)
	var uploadedPath, uploadedType string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		uploadedPath, uploadedType = r.URL.Path, r.Header.Get("Content-Type")
		p, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		uploads <- p
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	storage := newMediaReferenceStorage(config.MediaReferenceStorageConfig{
		Enabled: true, Endpoint: server.URL, PublicEndpoint: "https://images.example.com",
		Bucket: "private-media", AccessKeyID: "test-access", SecretAccessKey: "test-secret",
	})
	blob := []byte("decoded image fixture")
	const external = "https://external.example.com/ref.png"
	body, err := json.Marshal(map[string]any{"image_urls": []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(blob), external}})
	require.NoError(t, err)
	staged, err := storage.stageAsyncImages(context.Background(), body)
	require.NoError(t, err)
	require.Equal(t, blob, <-uploads)
	require.Equal(t, "image/png", uploadedType)
	var payload struct {
		ImageURLs []string `json:"image_urls"`
	}
	require.NoError(t, json.Unmarshal(staged, &payload))
	require.Len(t, payload.ImageURLs, 2)
	require.Equal(t, external, payload.ImageURLs[1])
	signed, err := url.Parse(payload.ImageURLs[0])
	require.NoError(t, err)
	require.Equal(t, "https", signed.Scheme)
	require.Equal(t, "images.example.com", signed.Host)
	require.Equal(t, uploadedPath, signed.Path)
	require.True(t, strings.HasPrefix(signed.Path, "/private-media/image-inputs/"))
	require.NotEmpty(t, signed.Query().Get("X-Amz-Signature"))
	require.Equal(t, "host", signed.Query().Get("X-Amz-SignedHeaders"))
}
