package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/lib/pq"
)

type SEPIntegrationSummary struct {
	IntegrationID string `json:"integration_id"`
	Enabled       bool   `json:"enabled"`
	Legacy        bool   `json:"legacy"`
}

type SEPIntegrationPatch struct {
	Enabled              *bool   `json:"enabled"`
	SigningKeyID         *string `json:"signing_key_id"`
	SigningPublicKey     *string `json:"signing_public_key"`
	EncryptionKeyID      *string `json:"encryption_key_id"`
	EncryptionPublicKey  *string `json:"encryption_public_key"`
	ChatGroupID          *int64  `json:"chat_group_id"`
	ImageGroupID         *int64  `json:"image_group_id"`
	VideoGroupID         *int64  `json:"video_group_id"`
	BalanceWebhookURL    *string `json:"balance_webhook_url"`
	DirectBillingEnabled *bool   `json:"direct_billing_enabled"`
}

func (s *SEPService) integrationBySigningKey(ctx context.Context, keyID string) (*SEPConfig, bool, error) {
	legacy, err := s.Config(ctx)
	if err != nil {
		return nil, false, err
	}
	if keyID != "" && keyID == legacy.SigningKeyID {
		return legacy, true, nil
	}
	if keyID == "" || len(keyID) > 100 || sepID(keyID) != nil {
		return nil, false, SEPFailure(401, "INVALID_SERVICE_AUTH", "服务身份或协议版本无效", "authenticate")
	}
	c, err := readSEPIntegration(s.db.QueryRowContext(ctx, `SELECT config FROM sep_integrations WHERE signing_key_id=$1`, keyID))
	if errors.Is(err, sql.ErrNoRows) {
		err = SEPFailure(401, "INVALID_SERVICE_AUTH", "服务身份或协议版本无效", "authenticate")
	}
	return c, false, err
}

func (s *SEPService) IntegrationConfig(ctx context.Context, id string) (*SEPConfig, error) {
	legacy, err := s.Config(ctx)
	if err != nil || id == "" || id == legacy.IntegrationID {
		return legacy, err
	}
	c, err := readSEPIntegration(s.db.QueryRowContext(ctx, `SELECT config FROM sep_integrations WHERE integration_id=$1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		err = SEPFailure(404, "SEP_INTEGRATION_NOT_FOUND", "SEP 接入不存在", "config")
	}
	return c, err
}

func readSEPIntegration(row interface{ Scan(...any) error }) (*SEPConfig, error) {
	var raw []byte
	if err := row.Scan(&raw); err != nil {
		return nil, err
	}
	var c SEPConfig
	return &c, json.Unmarshal(raw, &c)
}

func (s *SEPService) ListIntegrations(ctx context.Context) ([]SEPIntegrationSummary, error) {
	legacy, err := s.storedLegacyConfig(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT integration_id, COALESCE((config->>'enabled')::boolean, false) FROM sep_integrations ORDER BY integration_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SEPIntegrationSummary{}
	if legacy != nil {
		out = append(out, SEPIntegrationSummary{IntegrationID: legacy.IntegrationID, Enabled: legacy.Enabled, Legacy: true})
	}
	for rows.Next() {
		var c SEPIntegrationSummary
		if err = rows.Scan(&c.IntegrationID, &c.Enabled); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func sepIntegrationWriteError(err error) error {
	var conflict *pq.Error
	if errors.As(err, &conflict) && conflict.Code == "23505" {
		return sepConflict("SEP_INTEGRATION_IDENTITY_CONFLICT", "接入编号或签名 Key ID 已被使用")
	}
	return err
}

func (s *SEPService) CreateIntegration(ctx context.Context, c *SEPConfig) error {
	c.Enabled = false
	if err := s.validateIntegrationConfig(ctx, c, &SEPConfig{}, true); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sep_integrations(integration_id,signing_key_id,config) VALUES($1,$2,$3::jsonb)`, c.IntegrationID, c.SigningKeyID, string(sepJSON(c)))
	return sepIntegrationWriteError(err)
}

func (s *SEPService) UpdateIntegration(ctx context.Context, id string, p SEPIntegrationPatch) (*SEPConfig, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `SELECT config FROM sep_integrations WHERE integration_id=$1`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, SEPFailure(404, "SEP_INTEGRATION_NOT_FOUND", "未找到客户接入，正式接入请使用原配置接口", "config")
	}
	if err != nil {
		return nil, err
	}
	var old SEPConfig
	if err = json.Unmarshal(raw, &old); err != nil {
		return nil, err
	}
	c := old
	setSEPField(&c.Enabled, p.Enabled)
	setSEPField(&c.SigningKeyID, p.SigningKeyID)
	setSEPField(&c.SigningPublicKey, p.SigningPublicKey)
	setSEPField(&c.EncryptionKeyID, p.EncryptionKeyID)
	setSEPField(&c.EncryptionPublicKey, p.EncryptionPublicKey)
	setSEPField(&c.ChatGroupID, p.ChatGroupID)
	setSEPField(&c.ImageGroupID, p.ImageGroupID)
	setSEPField(&c.VideoGroupID, p.VideoGroupID)
	setSEPField(&c.BalanceWebhookURL, p.BalanceWebhookURL)
	setSEPField(&c.DirectBillingEnabled, p.DirectBillingEnabled)
	// Disabling must still work after a group or callback has become invalid.
	paused := old
	paused.Enabled = false
	if c.Enabled || c != paused {
		if err = s.validateIntegrationConfig(ctx, &c, &old, true); err != nil {
			return nil, err
		}
	}
	res, err := s.db.ExecContext(ctx, `UPDATE sep_integrations SET signing_key_id=$2,config=$3::jsonb WHERE integration_id=$1 AND config=$4::jsonb`, id, c.SigningKeyID, string(sepJSON(c)), string(raw))
	if err != nil {
		return nil, sepIntegrationWriteError(err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, sepConflict("SEP_INTEGRATION_CHANGED", "接入配置已被修改，请刷新后重试")
	}
	return &c, nil
}

func setSEPField[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

// A paused customer can reconcile earlier activity, but cannot start any new billable work.
func sepAllowsExistingWork(r *http.Request) bool {
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/v1/sep/") {
		switch r.Method {
		case http.MethodGet:
			return true
		case http.MethodPost:
			return (strings.HasPrefix(path, "/api/v1/sep/executions/") && strings.HasSuffix(path, "/settlement")) ||
				(strings.HasPrefix(path, "/api/v1/sep/balance-events/") && strings.HasSuffix(path, "/ack"))
		}
		return false
	}
	if r.Method == http.MethodGet {
		return path == "/v1/sub2api/billing" || path == "/v1/sub2api/usage" || path == "/v1/sub2api/videos/usage" ||
			strings.HasPrefix(path, "/v1/videos/") || strings.HasPrefix(path, "/v1/images/tasks/") || strings.HasPrefix(path, "/v1/images/requests/")
	}
	return r.Method == http.MethodPut && sepGatewayMediaOperation(r.Method, path)
}
