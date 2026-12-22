package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestMediaReferenceURLPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, contentType string
		enabled                         bool
		status                          int
	}{
		{"old video upload", http.MethodPost, "/v1/videos/references", "multipart/form-data", true, http.StatusGone},
		{"video multipart", http.MethodPost, "/v1/videos", "multipart/form-data; boundary=test", true, http.StatusUnsupportedMediaType},
		{"video URL", http.MethodPost, "/v1/videos", "application/json", true, http.StatusNoContent},
		{"image multipart alias", http.MethodPost, "/images/edits/async", "Multipart/Form-Data; boundary=test", true, http.StatusUnsupportedMediaType},
		{"image URL", http.MethodPost, "/v1/images/edits/async", "application/json", true, http.StatusNoContent},
		{"legacy serving", http.MethodGet, "/media/video-inputs/file", "", true, http.StatusNoContent},
		{"legacy deployment", http.MethodPost, "/v1/videos/references", "multipart/form-data", false, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := gin.New()
			router.Handle(tc.method, tc.path, MediaReferenceURLPolicy(tc.enabled), func(c *gin.Context) {
				c.Status(http.StatusNoContent)
			})
			request := httptest.NewRequest(tc.method, tc.path, strings.NewReader("body"))
			request.Header.Set("Content-Type", tc.contentType)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, tc.status, response.Code)
		})
	}
}
