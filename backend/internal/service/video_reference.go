package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const VideoUploadMaxBytes int64 = 92 << 20
const videoReferenceImageMaxBytes = 10 << 20
const videoReferenceLifetimeSeconds int64 = 7 * 24 * 60 * 60

var videoAssetPattern = regexp.MustCompile(`^vref_[a-f0-9]{32}$`)

type videoReferenceRuntime struct {
	cfg               config.VideoLegacyConfig
	store             VideoStateStore
	objects           *mediaReferenceStorage
	uploads           chan struct{}
	downloads         chan struct{}
	cancel            context.CancelFunc
	done              chan struct{}
	now               func() time.Time
	uploadFailures    atomic.Int64
	signatureFailures atomic.Int64
	readFailures      atomic.Int64
	cleanupFailures   atomic.Int64
}

func newVideoReferenceRuntime(cfg config.VideoLegacyConfig, store VideoStateStore) (*videoReferenceRuntime, error) {
	if err := cfg.ValidateReference(); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(cfg.ReferenceDir) {
		return nil, fmt.Errorf("video reference directory must be absolute")
	}
	if err := os.MkdirAll(cfg.ReferenceDir, 0700); err != nil {
		return nil, fmt.Errorf("create video reference directory: %w", err)
	}
	info, err := os.Lstat(cfg.ReferenceDir)
	if err != nil {
		return nil, fmt.Errorf("inspect video reference directory: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("video reference root must be a directory and must not be a symbolic link")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &videoReferenceRuntime{cfg: cfg, store: store, uploads: make(chan struct{}, cfg.UploadConcurrency), downloads: make(chan struct{}, cfg.ReferenceDownloadConcurrency), cancel: cancel, done: make(chan struct{}), now: time.Now}
	go func() {
		defer close(r.done)
		r.cleanup(ctx)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.cleanup(ctx)
			}
		}
	}()
	return r, nil
}

func (s *OpenAIGatewayService) videoReferences() (*videoReferenceRuntime, error) {
	s.videoReferenceOnce.Do(func() {
		store, err := s.videoStore()
		if err != nil {
			s.videoReferenceErr = err
			return
		}
		if s.cfg == nil {
			s.videoReferenceErr = fmt.Errorf("video reference configuration unavailable")
			return
		}
		s.videoReferenceRuntime, s.videoReferenceErr = newVideoReferenceRuntime(s.cfg.VideoLegacy, store)
		if s.videoReferenceRuntime != nil {
			s.videoReferenceRuntime.objects = s.mediaReferences()
		}
	})
	return s.videoReferenceRuntime, s.videoReferenceErr
}

func (s *OpenAIGatewayService) AcquireVideoUpload(ctx context.Context) (func(), error) {
	// Bound memory before parsing; the runtime storage may remain disabled for native accounts.
	max := 2
	if s.cfg != nil && s.cfg.VideoLegacy.UploadConcurrency > 0 {
		max = s.cfg.VideoLegacy.UploadConcurrency
	}
	s.videoUploadOnce.Do(func() { s.videoUploads = make(chan struct{}, max) })
	select {
	case s.videoUploads <- struct{}{}:
		return func() { <-s.videoUploads }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, fmt.Errorf("video upload concurrency limit reached (%d)", cap(s.videoUploads))
	}
}

type videoReferenceManifest struct {
	SchemaVersion  int    `json:"schema_version"`
	AssetID        string `json:"asset_id"`
	ImageExtension string `json:"image_extension,omitempty"`
	VideoExtension string `json:"video_extension,omitempty"`
	ReadUntil      int64  `json:"read_until,omitempty"`
	CreatedAt      int64  `json:"created_at"`
	ExpiresAt      int64  `json:"expires_at"`
	SHA256         string `json:"sha256"`
	ByteLength     int64  `json:"byte_length"`
}

func (r *videoReferenceRuntime) unsigned(asset, extension string, expires int64, kid string) string {
	query := url.Values{"expires": {strconv.FormatInt(expires, 10)}, "kid": {kid}}
	return strings.TrimRight(r.cfg.PublicBaseURL, "/") + "/media/video-inputs/" + asset + extension + "?" + query.Encode()
}

func (r *videoReferenceRuntime) sign(asset, extension string, expires int64, kid string) string {
	key, _ := base64.StdEncoding.DecodeString(r.cfg.SigningKeys[kid])
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(r.unsigned(asset, extension, expires, kid)))
	return hex.EncodeToString(mac.Sum(nil))
}

func (r *videoReferenceRuntime) save(ctx context.Context, key *APIKey, data []byte) (*VideoReference, error) {
	image := videoReferenceInput{data: data}
	if err := image.validate(1); err != nil {
		return nil, err
	}
	refs, err := r.saveBatch(ctx, key, []videoReferenceInput{image})
	if err != nil {
		return nil, err
	}
	return refs[0], nil
}

func (r *videoReferenceRuntime) saveBatch(ctx context.Context, key *APIKey, images []videoReferenceInput) (references []*VideoReference, saveErr error) {
	defer func() {
		if saveErr != nil {
			r.uploadFailures.Add(1)
			slog.Warn("video_reference.upload_failed", "api_key_id", key.ID, "reason", saveErr.Error())
		}
	}()
	select {
	case r.uploads <- struct{}{}:
		defer func() { <-r.uploads }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if r.objects == nil {
		unlock, err := videoDiskLock(ctx, r.cfg.ReferenceDir)
		if err != nil {
			return nil, videoError(503, "video_reference_storage_error", "Lock reference storage: "+err.Error())
		}
		defer unlock()
		var required int64
		for _, image := range images {
			required += image.size + 4096
		}
		if err := r.checkReferenceCapacity(ctx, required); err != nil {
			return nil, err
		}
	}
	now := r.now().UTC()
	for _, image := range images {
		ref, err := r.saveImage(ctx, key, image, now)
		if err != nil {
			r.removeReferences(references)
			return nil, videoError(503, "video_reference_storage_error", fmt.Sprintf("Save input_reference[%d]: %s", len(references)+1, err))
		}
		references = append(references, ref)
	}
	return references, nil
}

func (r *videoReferenceRuntime) checkReferenceCapacity(ctx context.Context, required int64) error {
	var used int64
	err := filepath.WalkDir(r.cfg.ReferenceDir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink in reference storage")
		}
		if !d.IsDir() {
			i, e := d.Info()
			if e != nil {
				return e
			}
			used += i.Size()
		}
		return ctx.Err()
	})
	if err != nil {
		return videoError(503, "video_reference_storage_error", "Scan reference storage: "+err.Error())
	}
	free, err := videoDiskFree(r.cfg.ReferenceDir)
	if err != nil {
		return videoError(503, "video_reference_storage_error", "Read reference disk capacity: "+err.Error())
	}
	if used+required > r.cfg.MaxStorageBytes || free < r.cfg.MinFreeBytes+required {
		slog.Warn("video_reference.capacity_exceeded", "bytes", used)
		return videoError(503, "video_reference_capacity_exceeded", fmt.Sprintf("Reference storage capacity: used=%d required=%d limit=%d free=%d minimum_free_after_save=%d bytes", used, required, r.cfg.MaxStorageBytes, free, r.cfg.MinFreeBytes))
	}
	return nil
}

// Called only for this request's references before a paid POST could reach upstream.
func (r *videoReferenceRuntime) removeReferences(references []*VideoReference) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, ref := range references {
		if err := r.store.VideoDeleteReference(ctx, ref.AssetID); err != nil {
			slog.Warn("video_reference.rollback_redis_failed", "asset_id", ref.AssetID, "reason", err.Error())
		}
		if ref.ObjectKey != "" {
			if r.objects != nil {
				r.objects.remove(ctx, ref.ObjectKey)
			}
			continue
		}
		if err := os.RemoveAll(filepath.Join(r.cfg.ReferenceDir, filepath.Dir(filepath.FromSlash(ref.RelativePath)))); err != nil {
			slog.Warn("video_reference.rollback_file_failed", "asset_id", ref.AssetID, "reason", err.Error())
		}
	}
}

func (r *videoReferenceRuntime) saveImage(ctx context.Context, key *APIKey, image videoReferenceInput, now time.Time) (*VideoReference, error) {
	if image.extension == "" || image.mimeType == "" {
		if err := image.validate(1); err != nil {
			return nil, err
		}
	}
	return r.saveReferenceFile(ctx, key, image, now, false)
}

func (r *videoReferenceRuntime) saveReferenceFile(ctx context.Context, key *APIKey, file videoReferenceInput, now time.Time, video bool) (*VideoReference, error) {
	asset := "vref_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if r.objects != nil {
		return r.saveReferenceObject(ctx, key, asset, file, now, video)
	}
	parent := filepath.Join(r.cfg.ReferenceDir, now.Format("2006/01/02"))
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, fmt.Errorf("create video reference date directory: %w", err)
	}
	staging := filepath.Join(parent, ".upload_"+asset)
	if err := os.Mkdir(staging, 0700); err != nil {
		return nil, fmt.Errorf("create video reference staging: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.RemoveAll(staging)
		}
	}()
	filename := "input" + file.extension
	ref := &VideoReference{SchemaVersion: 1, AssetID: asset, APIKeyID: key.ID, GroupID: derefGroupID(key.GroupID), RelativePath: filepath.ToSlash(filepath.Join(now.Format("2006/01/02"), asset, filename)), MimeType: file.mimeType, ByteLength: file.size, SHA256: file.sha256, Width: file.width, Height: file.height, CreatedAt: now.Unix(), ExpiresAt: now.Unix() + videoReferenceLifetimeSeconds}
	manifest := videoReferenceManifest{SchemaVersion: 1, AssetID: asset, CreatedAt: ref.CreatedAt, ExpiresAt: ref.ExpiresAt, SHA256: ref.SHA256, ByteLength: ref.ByteLength}
	if video {
		// A task accepted just before expiry may still need the file for its full lifetime.
		ref.ReadUntil = ref.ExpiresAt + int64(openAIVideoTaskTTL/time.Second)
		manifest.VideoExtension, manifest.ReadUntil = file.extension, ref.ReadUntil
	} else {
		ref.SigningKeyID = r.cfg.SigningKeyID
		ref.SignedURL = r.signedReferenceURL(asset, file.extension, ref.ExpiresAt)
		manifest.ImageExtension = file.extension
	}
	input, err := file.open()
	if err != nil {
		return nil, fmt.Errorf("open reference file: %w", err)
	}
	defer input.Close()
	output, err := os.OpenFile(filepath.Join(staging, filename), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("create reference file: %w", err)
	}
	written, err := io.Copy(output, input)
	if err == nil {
		err = output.Sync()
	}
	closeErr := output.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if written != file.size {
		return nil, fmt.Errorf("reference file byte length changed: expected=%d actual=%d", file.size, written)
	}
	manifestJSON, _ := json.Marshal(manifest)
	if err = writeVideoFile(filepath.Join(staging, "manifest.json"), manifestJSON); err != nil {
		return nil, err
	}
	final := filepath.Join(parent, asset)
	if _, err = os.Lstat(final); !os.IsNotExist(err) {
		return nil, fmt.Errorf("video reference collision")
	}
	if err = os.Rename(staging, final); err != nil {
		return nil, fmt.Errorf("publish video reference")
	}
	published = true
	if err = r.store.VideoSaveReference(ctx, ref); err != nil {
		_ = os.RemoveAll(final)
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if rollbackErr := r.store.VideoDeleteReference(rollbackCtx, ref.AssetID); rollbackErr != nil {
			slog.Warn("video_reference.rollback_redis_failed", "asset_id", ref.AssetID, "reason", rollbackErr.Error())
		}
		return nil, fmt.Errorf("register video reference in Redis: %w", err)
	}
	slog.Info("video_reference.saved", "asset_id", asset, "bytes", ref.ByteLength, "expires_at", ref.ExpiresAt)
	return ref, nil
}

func (r *videoReferenceRuntime) signedReferenceURL(asset, extension string, expires int64) string {
	kid := r.cfg.SigningKeyID
	return r.unsigned(asset, extension, expires, kid) + "&signature=" + r.sign(asset, extension, expires, kid)
}

func writeVideoFile(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create video reference file")
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("write video reference file")
	}
	return nil
}

func (s *OpenAIGatewayService) ServeVideoReference(w http.ResponseWriter, req *http.Request, filename string) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", 405)
		return
	}
	r, err := s.videoReferences()
	if err != nil {
		http.Error(w, "video reference service unavailable", 503)
		return
	}
	extension := filepath.Ext(filename)
	asset := strings.TrimSuffix(filename, extension)
	mimeType, validExtension := videoImageMimeType(extension)
	videoType := videoFileMimeType(extension)
	if videoType != "" {
		mimeType, validExtension = videoType, true
	}
	query, parseErr := url.ParseQuery(req.URL.RawQuery)
	valid := parseErr == nil && validExtension && videoAssetPattern.MatchString(asset) && len(query) == 3
	for _, name := range []string{"expires", "kid", "signature"} {
		valid = valid && len(query[name]) == 1
	}
	expires, err := strconv.ParseInt(query.Get("expires"), 10, 64)
	kid := query.Get("kid")
	sig, decodeErr := hex.DecodeString(query.Get("signature"))
	_, known := r.cfg.SigningKeys[kid]
	if !valid || err != nil || strconv.FormatInt(expires, 10) != query.Get("expires") || !known || decodeErr != nil || len(sig) != 32 {
		r.signatureFailures.Add(1)
		slog.Warn("video_reference.signature_rejected")
		http.Error(w, "invalid signature", 403)
		return
	}
	expected, _ := hex.DecodeString(r.sign(asset, extension, expires, kid))
	if !hmac.Equal(expected, sig) {
		r.signatureFailures.Add(1)
		slog.Warn("video_reference.signature_rejected")
		http.Error(w, "invalid signature", 403)
		return
	}
	if r.now().Unix() >= expires {
		http.Error(w, "reference expired", 410)
		return
	}
	readError := func(status int, message string) {
		r.readFailures.Add(1)
		slog.Warn("video_reference.read_failed", "asset_id", asset, "status", status)
		http.Error(w, message, status)
	}
	ref, err := r.store.VideoLoadReference(req.Context(), asset)
	if errors.Is(err, redis.Nil) {
		readError(404, "reference not found")
		return
	}
	if err != nil {
		readError(503, "reference storage unavailable")
		return
	}
	validLifetime := ref.ExpiresAt == expires && ref.SigningKeyID == kid && ref.ReadUntil == 0
	var maxBytes int64 = videoReferenceImageMaxBytes
	if videoType != "" {
		validLifetime = ref.ReadUntil > ref.ExpiresAt && expires <= ref.ReadUntil
		maxBytes = VideoReferenceFileMaxBytes
	}
	if ref.AssetID != asset || !validLifetime || ref.SchemaVersion != 1 || ref.MimeType != mimeType || ref.ByteLength < 1 || ref.ByteLength > maxBytes {
		readError(403, "invalid reference")
		return
	}
	select {
	case r.downloads <- struct{}{}:
		defer func() { <-r.downloads }()
	default:
		readError(429, fmt.Sprintf("reference download concurrency limit reached (%d)", cap(r.downloads)))
		return
	}
	root, err := os.OpenRoot(r.cfg.ReferenceDir)
	if err != nil {
		readError(503, "reference storage unavailable")
		return
	}
	defer root.Close()
	relative := filepath.FromSlash(ref.RelativePath)
	imageFilename := "input" + extension
	expectedPath := filepath.Join(time.Unix(ref.CreatedAt, 0).UTC().Format("2006/01/02"), asset, imageFilename)
	if relative != expectedPath {
		readError(403, "invalid reference")
		return
	}
	// Reject symlinks in every component, even links that stay inside the root.
	parts := strings.Split(filepath.ToSlash(relative), "/")
	partPath := ""
	for _, part := range parts {
		partPath = filepath.Join(partPath, part)
		i, e := root.Lstat(partPath)
		if e != nil {
			if os.IsNotExist(e) {
				readError(404, "reference not found")
			} else {
				readError(503, "reference read failed")
			}
			return
		}
		if i.Mode()&os.ModeSymlink != 0 {
			readError(403, "invalid reference")
			return
		}
	}
	f, err := root.Open(relative)
	if err != nil {
		readError(503, "reference read failed")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != ref.ByteLength {
		readError(503, "reference file invalid")
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	var reader io.ReadSeeker = f
	if r.cfg.ReferenceBytesPerSecond > 0 {
		reader = &videoThrottledFile{ReadSeeker: f, ctx: req.Context(), rate: r.cfg.ReferenceBytesPerSecond, start: time.Now()}
	}
	http.ServeContent(w, req, imageFilename, time.Unix(ref.CreatedAt, 0), reader)
}

func videoImageMimeType(extension string) (string, bool) {
	switch extension {
	case ".png":
		return "image/png", true
	case ".jpg":
		return "image/jpeg", true
	case ".gif":
		return "image/gif", true
	case ".webp":
		return "image/webp", true
	case ".bmp":
		return "image/bmp", true
	case ".tiff":
		return "image/tiff", true
	default:
		return "", false
	}
}

type videoThrottledFile struct {
	io.ReadSeeker
	ctx   context.Context
	rate  int
	start time.Time
	bytes int64
}

func (r *videoThrottledFile) Read(p []byte) (int, error) {
	if len(p) > 32<<10 {
		p = p[:32<<10]
	}
	n, err := r.ReadSeeker.Read(p)
	r.bytes += int64(n)
	wait := time.Duration(float64(r.bytes)/float64(r.rate)*float64(time.Second)) - time.Since(r.start)
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.ctx.Done():
			return n, r.ctx.Err()
		}
	}
	return n, err
}

func (r *videoReferenceRuntime) cleanup(ctx context.Context) {
	unlock, err := videoDiskLock(ctx, r.cfg.ReferenceDir)
	if err != nil {
		return
	}
	defer unlock()
	now := r.now().Unix()
	var directoryBytes, directoryFiles, expiredBacklog int64
	defer func() {
		slog.Info("video_reference.metrics", "directory_bytes", directoryBytes, "directory_files", directoryFiles,
			"expired_backlog", expiredBacklog, "upload_failures", r.uploadFailures.Load(),
			"signature_failures", r.signatureFailures.Load(), "read_failures", r.readFailures.Load(),
			"cleanup_failures", r.cleanupFailures.Load())
	}()
	err = filepath.WalkDir(r.cfg.ReferenceDir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), ".upload_vref_") {
			info, e := d.Info()
			if e == nil && now-info.ModTime().Unix() > 3600 {
				if e = os.RemoveAll(path); e != nil {
					r.cleanupFailures.Add(1)
					slog.Warn("video_reference.staging_cleanup_failed")
				}
			}
			return filepath.SkipDir
		}
		if !d.IsDir() {
			info, e := d.Info()
			if e != nil {
				return e
			}
			directoryBytes += info.Size()
			directoryFiles++
		}
		if d.Name() != "manifest.json" || d.IsDir() {
			return nil
		}
		f, e := os.Open(path)
		if e != nil {
			return e
		}
		data, e := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		var m videoReferenceManifest
		if e != nil || len(data) > 4096 || json.Unmarshal(data, &m) != nil || m.SchemaVersion != 1 || !videoAssetPattern.MatchString(m.AssetID) || filepath.Base(filepath.Dir(path)) != m.AssetID || m.ExpiresAt != m.CreatedAt+videoReferenceLifetimeSeconds {
			r.cleanupFailures.Add(1)
			slog.Warn("video_reference.invalid_manifest")
			return nil
		}
		extension := m.ImageExtension
		if extension == "" {
			extension = ".png"
		}
		_, validFile := videoImageMimeType(extension)
		deleteAt := m.ExpiresAt
		if m.VideoExtension != "" {
			extension = m.VideoExtension
			deleteAt = m.ReadUntil
			validFile = videoFileMimeType(extension) != "" && deleteAt == m.ExpiresAt+int64(openAIVideoTaskTTL/time.Second)
		}
		if !validFile {
			r.cleanupFailures.Add(1)
			slog.Warn("video_reference.invalid_manifest")
			return nil
		}
		if now < deleteAt {
			return nil
		}
		dir := filepath.Dir(path)
		expiredBacklog++
		imagePath := filepath.Join(dir, "input"+extension)
		imageInfo, _ := os.Lstat(imagePath)
		if e = os.Remove(imagePath); e != nil && !os.IsNotExist(e) {
			r.cleanupFailures.Add(1)
			slog.Warn("video_reference.cleanup_failed", "asset_id", m.AssetID)
			return nil
		}
		if imageInfo != nil && imageInfo.Mode().IsRegular() {
			directoryBytes -= imageInfo.Size()
			directoryFiles--
		}
		if e = os.Remove(path); e != nil {
			return e
		}
		directoryBytes -= int64(len(data))
		directoryFiles--
		expiredBacklog--
		_ = os.Remove(dir)
		for parent := filepath.Dir(dir); parent != r.cfg.ReferenceDir; parent = filepath.Dir(parent) {
			if e = os.Remove(parent); e != nil {
				break
			}
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		r.cleanupFailures.Add(1)
		slog.Warn("video_reference.cleanup_scan_failed")
	}
}
