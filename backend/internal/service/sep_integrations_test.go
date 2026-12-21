package service

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type sepIntegrationListSettings struct {
	SettingRepository
	raw string
	err error
}

func (s sepIntegrationListSettings) GetValue(context.Context, string) (string, error) {
	return s.raw, s.err
}

func TestSEPListIntegrations(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	s := &SEPService{db: db, settings: &SettingService{settingRepo: sepIntegrationListSettings{err: ErrSettingNotFound}}}
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"integration_id", "enabled"}) }

	mock.ExpectQuery(`FROM sep_integrations ORDER BY integration_id`).WillReturnRows(rows())
	entries, err := s.ListIntegrations(t.Context())
	require.NoError(t, err)
	require.Equal(t, []SEPIntegrationSummary{}, entries)

	mock.ExpectQuery(`FROM sep_integrations ORDER BY integration_id`).WillReturnRows(rows().AddRow("sep-yuutong", false))
	entries, err = s.ListIntegrations(t.Context())
	require.NoError(t, err)
	require.Equal(t, []SEPIntegrationSummary{{IntegrationID: "sep-yuutong"}}, entries)

	s.settings.settingRepo = sepIntegrationListSettings{raw: `{"enabled":false}`}
	mock.ExpectQuery(`FROM sep_integrations ORDER BY integration_id`).WillReturnRows(rows().AddRow("sep-yuutong", true))
	entries, err = s.ListIntegrations(t.Context())
	require.NoError(t, err)
	require.Equal(t, []SEPIntegrationSummary{{Legacy: true}, {IntegrationID: "sep-yuutong", Enabled: true}}, entries)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestSEPMultipleIntegrationsPostgres(t *testing.T) {
	s, db, settings := balanceTestService(t)
	ctx := t.Context()
	newIdentity := func(id, keyID string) (SEPConfig, ed25519.PrivateKey) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		der, err := x509.MarshalPKIXPublicKey(pub)
		require.NoError(t, err)
		return SEPConfig{IntegrationID: id, SigningKeyID: keyID, SigningPublicKey: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), Enabled: true}, priv
	}
	legacy, legacyKey := newIdentity("sep-test", "legacy-sign")
	customer, customerKey := newIdentity("customer", "customer-sign")
	settings.cfg = legacy
	_, err := db.Exec(`INSERT INTO settings(key,value) VALUES('sep_integration_v1',$1)`, string(sepJSON(legacy)))
	require.NoError(t, err)
	put := func(c SEPConfig) error {
		_, err := db.Exec(`INSERT INTO sep_integrations(integration_id,signing_key_id,config) VALUES($1,$2,$3::jsonb)`, c.IntegrationID, c.SigningKeyID, string(sepJSON(c)))
		return sepIntegrationWriteError(err)
	}
	collision := customer
	collision.SigningKeyID = legacy.SigningKeyID
	require.ErrorContains(t, put(collision), "SEP_INTEGRATION_IDENTITY_CONFLICT")
	require.NoError(t, put(customer))
	collision = legacy
	collision.SigningKeyID = customer.SigningKeyID
	_, err = db.Exec(`UPDATE settings SET value=$1 WHERE key='sep_integration_v1'`, string(sepJSON(collision)))
	require.ErrorContains(t, sepIntegrationWriteError(err), "SEP_INTEGRATION_IDENTITY_CONFLICT")
	_, err = db.Exec(`SET LOCAL sep.key_management='on';
INSERT INTO sep_enterprises(id,integration_id,enterprise_id,registration_ref,registration_hash,user_id,company_name,admin_email)
VALUES(2,'customer','ent-test','reg-test','hash',2,'Customer company','customer@example.test');
INSERT INTO api_keys(id,user_id) VALUES(2,1);
INSERT INTO sep_credentials(id,enterprise_pk,kind,api_key_id,encryption_key_id,masked_key,encrypted_key)
VALUES('legacy-cred',1,'chat',2,'enc','legacy','sealed'),('client-cred',2,'chat',1,'enc','client','sealed');`)
	require.NoError(t, err)

	request := func(method, path, keyID, nonce, bearer string, key ed25519.PrivateKey) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("X-SEP-Version", "1")
		r.Header.Set("X-SEP-Key-ID", keyID)
		r.Header.Set("X-SEP-Timestamp", strconv.FormatInt(time.Now().Unix(), 10))
		r.Header.Set("X-SEP-Nonce", nonce)
		r.Header.Set("X-SEP-Enterprise-ID", "ent-test")
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		r.Header.Set("X-SEP-Signature", base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(SEPCanonicalRequest(r, nil)))))
		return r
	}
	for _, test := range []struct {
		cfg SEPConfig
		key ed25519.PrivateKey
	}{{legacy, legacyKey}, {customer, customerKey}} {
		r := request(http.MethodGet, "/api/v1/sep/enterprises/ent-test", test.cfg.SigningKeyID, "same-nonce", "", test.key)
		cfg, err := s.Authenticate(ctx, r, nil)
		require.NoError(t, err)
		require.Equal(t, test.cfg.IntegrationID, cfg.IntegrationID)
		_, err = s.Authenticate(ctx, r, nil)
		require.ErrorContains(t, err, "SERVICE_REPLAY_REJECTED")
	}
	legacyList, err := s.ListEnterprises(ctx, legacy.IntegrationID, 100)
	require.NoError(t, err)
	customerList, err := s.ListEnterprises(ctx, customer.IntegrationID, 100)
	require.NoError(t, err)
	require.Len(t, legacyList, 1)
	require.Len(t, customerList, 1)
	require.Equal(t, legacyList[0].EnterpriseID, customerList[0].EnterpriseID)
	require.NotEqual(t, legacyList[0].ComputeAccountID, customerList[0].ComputeAccountID)

	legacyBearer := &APIKey{ID: 2, UserID: 1, Key: "legacy-bearer"}
	r := request(http.MethodGet, "/v1/models", customer.SigningKeyID, "cross-key", legacyBearer.Key, customerKey)
	_, err = s.AuthorizeGateway(ctx, r, legacyBearer)
	require.ErrorContains(t, err, "ENTERPRISE_KEY_MISMATCH")
	r = request(http.MethodGet, "/v1/models", legacy.SigningKeyID, "forged", legacyBearer.Key, customerKey)
	_, err = s.AuthorizeGateway(ctx, r, legacyBearer)
	require.ErrorContains(t, err, "INVALID_SERVICE_SIGNATURE")

	disabled := false
	_, err = s.UpdateIntegration(ctx, customer.IntegrationID, SEPIntegrationPatch{Enabled: &disabled})
	require.NoError(t, err)
	for i, path := range []string{"/api/v1/sep/enterprises", "/v1/chat/completions", "/v1/images/edits/async", "/v1/videos"} {
		r = request(http.MethodPost, path, customer.SigningKeyID, "disabled-"+strconv.Itoa(i), "", customerKey)
		_, err = s.Authenticate(ctx, r, nil)
		require.ErrorContains(t, err, "SEP_INTEGRATION_DISABLED")
	}
	r = request(http.MethodPost, "/api/v1/sep/executions/old/settlement", customer.SigningKeyID, "old-settlement", "", customerKey)
	_, err = s.Authenticate(ctx, r, nil)
	require.NoError(t, err)
	r = request(http.MethodGet, "/v1/models", legacy.SigningKeyID, "legacy-still-works", legacyBearer.Key, legacyKey)
	_, err = s.AuthorizeGateway(ctx, r, legacyBearer)
	require.NoError(t, err)

	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test"}`))
	r.Header.Set("Authorization", "Bearer customer-bearer")
	r.Header.Set("X-Compute-Billing-Mode", "direct")
	_, err = s.AuthorizeGateway(ctx, r, &APIKey{ID: 1, UserID: 2, Key: "customer-bearer"})
	require.ErrorContains(t, err, "SEP_DISABLED")

	for _, change := range []SEPBalanceChange{
		{UserID: 1, BusinessRef: "same-ref", Operation: "add", Amount: "2", Currency: "CNY"},
		{UserID: 2, BusinessRef: "same-ref", Operation: "add", Amount: "3", Currency: "CNY"},
	} {
		_, err = s.AdjustAccountBalance(ctx, change)
		require.NoError(t, err)
	}
	legacy.BalanceWebhookURL = "https://legacy.example.test/events"
	customer.BalanceWebhookURL = "https://customer.example.test/events"
	for _, tc := range []struct {
		config  SEPConfig
		account string
		amount  string
	}{{legacy, "1", "2.000000"}, {customer, "2", "3.000000"}} {
		balance, err := s.Balance(ctx, tc.config.IntegrationID, "ent-test")
		require.NoError(t, err)
		require.Equal(t, tc.amount, balance.Available)
		var delivered int
		err = s.deliverSEPBalanceBatch(ctx, &tc.config, func(_ context.Context, target, id string, payload []byte) error {
			delivered++
			var event struct {
				Account json.Number `json:"compute_account_id"`
				EventID string      `json:"event_id"`
			}
			require.NoError(t, json.Unmarshal(payload, &event))
			require.Equal(t, tc.account, event.Account.String())
			require.Equal(t, id, event.EventID)
			require.Equal(t, tc.config.BalanceWebhookURL, target)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, delivered)
	}
}
