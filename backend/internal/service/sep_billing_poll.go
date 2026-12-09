package service

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

const (
	sepBillingPollDefault = 5 * time.Second
	sepVideoPollTimeout   = 15 * time.Second
	sepVideoRefreshLimit  = 8
)

type sepBillingRefreshKey struct{}

func (s *SEPService) scheduleVideoBillingRefresh(id, integration, execution string) {
	if s.RefreshVideo == nil {
		return
	}
	s.videoRefreshMu.Lock()
	if _, busy := s.videoRefreshes[id]; busy || len(s.videoRefreshes) >= sepVideoRefreshLimit {
		s.videoRefreshMu.Unlock()
		return
	}
	if s.videoRefreshes == nil {
		s.videoRefreshes = make(map[string]struct{})
	}
	s.videoRefreshes[id] = struct{}{}
	s.videoRefreshMu.Unlock()
	go func() {
		defer func() {
			s.videoRefreshMu.Lock()
			delete(s.videoRefreshes, id)
			s.videoRefreshMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), sepVideoPollTimeout)
		defer cancel()
		s.refreshVideoBilling(context.WithValue(ctx, sepBillingRefreshKey{}, true), integration, execution)
	}()
}

func (s *SEPService) markStaleBilling(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `WITH stale AS (
		SELECT id FROM sep_executions
		WHERE fee_status='pending' AND execution_status IN ('received','running','unknown')
		  AND updated_at<NOW()-INTERVAL '10 minutes'
		ORDER BY updated_at,id LIMIT 1000 FOR UPDATE SKIP LOCKED
	)
	UPDATE sep_executions x SET execution_status='unknown',fee_status='reconciling',
		billing_error=COALESCE(NULLIF(x.billing_error,''),'No final usage evidence was recorded within 10 minutes of the last execution update'),
		resource_version=resource_version+1 FROM stale WHERE x.id=stale.id`)
	return err
}

type sepBacklogCount struct {
	Count            int64 `json:"count"`
	OldestAgeSeconds int64 `json:"oldest_age_seconds"`
}

type SEPBillingBacklog struct {
	FeeUnconfirmed    sepBacklogCount `json:"fee_unconfirmed"`
	SettlementPending sepBacklogCount `json:"settlement_pending"`
	InsufficientFunds sepBacklogCount `json:"insufficient_funds"`
}

func (s *SEPService) BillingBacklog(ctx context.Context, integration string) (SEPBillingBacklog, error) {
	var out SEPBillingBacklog
	err := s.db.QueryRowContext(ctx, `WITH backlog AS (
		SELECT x.created_at,x.finalized_at,x.fee_status,
		       CASE WHEN p.execution_pk IS NOT NULL THEN e.available_cny<p.paid_cny
		            WHEN x.billing_origin='compute' THEN e.available_cny<x.gross_cny ELSE FALSE END AS short
		FROM sep_executions x
		JOIN sep_enterprises e ON e.id=x.enterprise_pk
		LEFT JOIN sep_pending_settlements p ON p.execution_pk=x.id
		WHERE x.integration_id=$1 AND NOT EXISTS (SELECT 1 FROM sep_settlements s WHERE s.execution_pk=x.id)
	)
	SELECT count(*) FILTER (WHERE fee_status<>'final'),
	       COALESCE(EXTRACT(EPOCH FROM NOW()-min(created_at) FILTER (WHERE fee_status<>'final'))::bigint,0),
	       count(*) FILTER (WHERE fee_status='final'),
	       COALESCE(EXTRACT(EPOCH FROM NOW()-min(finalized_at) FILTER (WHERE fee_status='final'))::bigint,0),
	       count(*) FILTER (WHERE fee_status='final' AND short),
	       COALESCE(EXTRACT(EPOCH FROM NOW()-min(finalized_at) FILTER (WHERE fee_status='final' AND short))::bigint,0)
	FROM backlog`, integration).Scan(&out.FeeUnconfirmed.Count, &out.FeeUnconfirmed.OldestAgeSeconds,
		&out.SettlementPending.Count, &out.SettlementPending.OldestAgeSeconds,
		&out.InsufficientFunds.Count, &out.InsufficientFunds.OldestAgeSeconds)
	return out, err
}

type sepVideoPoll struct {
	id    string
	lease time.Time
	after time.Time
}

func (s *SEPService) claimVideoPoll(ctx context.Context, key *APIKey, task string, background bool) (sepVideoPoll, error) {
	var p sepVideoPoll
	// The database serializes claims across replicas. No transaction or row lock
	// is held while waiting for the provider. Expiry recovers abandoned claims.
	err := s.db.QueryRowContext(ctx, `UPDATE sep_executions SET video_poll_lease_until=clock_timestamp()+INTERVAL '30 seconds'
		WHERE enterprise_pk=$1 AND api_key_id=$2 AND task_id=$3 AND kind='video'
		  AND (NOT $4 OR fee_status<>'final')
		  AND COALESCE(video_poll_lease_until,'-infinity')<=clock_timestamp()
		  AND COALESCE(video_poll_after,'-infinity')<=clock_timestamp()
		RETURNING id,video_poll_lease_until`, key.SEP.EnterprisePK, key.ID, task, background).Scan(&p.id, &p.lease)
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	var after sql.NullTime
	err = s.db.QueryRowContext(ctx, `SELECT id,video_poll_after FROM sep_executions
		WHERE enterprise_pk=$1 AND api_key_id=$2 AND task_id=$3 AND kind='video'`, key.SEP.EnterprisePK, key.ID, task).Scan(&p.id, &after)
	p.after = after.Time
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return p, err
}

func (s *SEPService) finishVideoPoll(ctx context.Context, p sepVideoPoll, after time.Time) error {
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var deadline any
	if !after.IsZero() {
		deadline = after
	}
	_, err := s.db.ExecContext(save, `UPDATE sep_executions SET video_poll_lease_until=NULL,video_poll_after=$3
		WHERE id=$1 AND video_poll_lease_until=$2`, p.id, p.lease, deadline)
	return err
}

func videoPollWaitMS(after, now time.Time) int64 {
	d := after.Sub(now)
	if d <= 0 {
		return 0
	}
	return 1 + (d - 1).Milliseconds()
}

func videoPollRetryAt(value string, now time.Time) time.Time {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 63); err == nil && seconds <= uint64((1<<63-1)/int64(time.Second)) {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if date, err := http.ParseTime(value); err == nil && date.After(now) {
		return date
	}
	return time.Time{}
}

// Cached queries skip the upstream account queue. Only the lease holder takes a slot.
func (s *OpenAIGatewayService) ForwardSEPVideoQuery(ctx context.Context, c *gin.Context, account *Account, key *APIKey, task string, acquire func() (func(), bool)) (*OpenAIForwardResult, error) {
	background, _ := ctx.Value(sepBillingRefreshKey{}).(bool)
	ctx, cancel := context.WithTimeout(ctx, sepVideoPollTimeout)
	defer cancel()
	billing := key.SEP.Service
	poll, err := billing.claimVideoPoll(ctx, key, task, background)
	if err != nil {
		return nil, videoCause(503, "video_poll_unavailable", "Reserve video status refresh", err)
	}
	if poll.lease.IsZero() && (poll.id != "" || background) {
		if background {
			return nil, nil
		}
		return nil, s.writeCachedVideoPoll(ctx, c, key, task, poll.after)
	}
	var retryAt time.Time
	if !poll.lease.IsZero() {
		defer func() {
			if err := billing.finishVideoPoll(ctx, poll, retryAt); err != nil {
				slog.Warn("sep.video_poll_release_failed", "compute_request_id", poll.id, "reason", safeVideoError(err))
			}
		}()
	}
	if acquire != nil {
		release, acquired := acquire()
		if !acquired {
			return nil, nil
		}
		if release != nil {
			defer release()
		}
	} else if s.concurrencyService != nil {
		slot, err := s.concurrencyService.AcquireAccountSlot(ctx, account.ID, account.Concurrency)
		if err != nil {
			return nil, videoCause(503, "video_poll_unavailable", "Acquire upstream account slot for video status refresh", err)
		}
		if !slot.Acquired {
			return nil, videoError(429, "rate_limit_error", "No upstream account slot is available for video status refresh")
		}
		if slot.ReleaseFunc != nil {
			defer slot.ReleaseFunc()
		}
	}
	result, err := s.forwardVideo(ctx, c, account, key, nil, task, false, "")
	retryAt = videoPollRetryAt(c.Writer.Header().Get("Retry-After"), time.Now())
	if !retryAt.IsZero() && err != nil && poll.id != "" {
		if saveErr := billing.rememberVideoBillingProblem(ctx, poll.id, "", err); saveErr != nil {
			slog.Warn("sep.video_poll_reason_save_failed", "compute_request_id", poll.id, "reason", safeVideoError(saveErr))
		}
	}
	return result, err
}

func (s *OpenAIGatewayService) rememberNativeVideoStatus(ctx context.Context, c *gin.Context, key *APIKey, account *Account, task, state string, observed int64) {
	meta, err := s.videoTaskMetadata(ctx, key, task)
	if err != nil || meta.Protocol != VideoProtocolOpenAI || meta.AccountID != account.ID {
		return
	}
	store, _ := s.videoStore()
	_, err = store.VideoObserve(ctx, VideoTaskMetadataKey(meta.GroupID, meta.APIKeyID, task), state, observed, contractFor(c).TaskError)
	if err != nil {
		slog.Warn("sep.video_poll_status_save_failed", "task_id", task, "reason", safeVideoError(err))
	}
}

func (s *OpenAIGatewayService) writeCachedVideoPoll(ctx context.Context, c *gin.Context, key *APIKey, task string, after time.Time) error {
	meta, err := s.videoTaskMetadata(ctx, key, task)
	if err != nil && !errors.Is(err, redis.Nil) {
		return videoCause(503, "video_task_metadata_unavailable", "Read last confirmed video status", err)
	}
	v := contractFor(c)
	if meta != nil {
		s.contractFromTask(ctx, c, key, meta, "cached")
	} else {
		v.TaskID, v.SubmissionStatus = &task, "accepted"
	}
	v.Billing = key.SEP.Service.videoTaskBilling(ctx, key, task)
	wait := videoPollWaitMS(after, time.Now())
	if wait == 0 {
		wait = sepBillingPollDefault.Milliseconds()
	}
	v.NextPollAfterMS = wait
	c.Header("Retry-After", strconv.FormatInt(1+(wait-1)/1000, 10))
	output := normalizedVideoTask{Object: "video", ID: task}
	if meta != nil {
		output.Model, output.Error = meta.RequestedModel, meta.TaskError
		if meta.LastStatus != "" {
			output.Status = meta.LastStatus
		}
	}
	writeVideoJSON(c, http.StatusOK, output)
	return nil
}
