package middleware

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// Apply this before API key authentication, which can parse multipart quote parameters.
func MediaReferenceURLPolicy(enabled bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		if enabled && c.Request.Method == http.MethodPost {
			path := strings.TrimPrefix(c.FullPath(), "/v1/")
			path = strings.TrimPrefix(path, "/")
			switch path {
			case "videos/references":
				c.AbortWithStatusJSON(http.StatusGone, gin.H{"error": gin.H{
					"code": "media_reference_upload_disabled", "message": "Store the reference video on SEP and submit its HTTPS URL in metadata.content.",
				}})
				return
			case "images/generations", "images/generations/async", "images/edits", "images/edits/async",
				"videos", "video/generations", "videos/generations", "videos/edits", "videos/extensions":
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Type"))), "multipart/") {
					c.AbortWithStatusJSON(http.StatusUnsupportedMediaType, gin.H{"error": gin.H{
						"code": "media_reference_url_required", "message": "Submit a JSON request with HTTPS reference URLs.",
					}})
					return
				}
			}
		}
		c.Next()
	}
}
