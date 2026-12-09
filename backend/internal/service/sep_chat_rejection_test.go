//go:build unit

package service

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSEPChatRejectionFinalizesOnlyWithoutDispatchOrAccounting(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare string
		wantFee string
		wantCNY string
	}{
		{name: "local rejection", wantFee: "final", wantCNY: "0.000000"},
		{name: "already reconciling", prepare: "UPDATE sep_executions SET fee_status='reconciling'", wantFee: "final", wantCNY: "0.000000"},
		{name: "dispatched", prepare: "UPDATE sep_executions SET dispatched_at=NOW()", wantFee: "pending"},
		{name: "usage", prepare: "INSERT INTO usage_logs(request_id,api_key_id) VALUES ('original-execution',1)", wantFee: "pending"},
		{name: "pending usage", prepare: "UPDATE sep_executions SET pending_usage='{}'", wantFee: "pending"},
		{name: "archived account charge", prepare: "INSERT INTO usage_billing_dedup_archive VALUES ('sep-account:original-execution',1)", wantFee: "pending"},
		{name: "pending settlement", prepare: `INSERT INTO sep_pending_settlements
			(integration_id,settlement_id,enterprise_pk,execution_pk,execution_id,request_hash,request,paid_cny)
			VALUES ('sep-test','pending',1,'original-execution','original','hash','{}',1)`, wantFee: "pending"},
		{name: "already billed", prepare: `UPDATE sep_executions SET execution_status='completed',fee_status='final',
			gross_cny=2.5,bill_id='bill_existing',bill_version=1,finalized_at=NOW()`, wantFee: "final", wantCNY: "2.500000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := &APIKey{}
			svc, repo := sepMediaFixture(t, "chat", "sep", key, &Account{ID: 5})
			_, err := repo.db.Exec(`
UPDATE sep_executions SET account_id=NULL;
CREATE TABLE usage_billing_dedup (request_id TEXT, api_key_id BIGINT);
CREATE TABLE usage_billing_dedup_archive (request_id TEXT, api_key_id BIGINT);`)
			require.NoError(t, err)
			key.SEP.Price.Price.Mode = BillingModeToken
			if tc.prepare != "" {
				_, err = repo.db.Exec(tc.prepare)
				require.NoError(t, err)
			}
			var wg sync.WaitGroup
			for i := 0; i < 4; i++ {
				wg.Go(func() { svc.FinishGateway(t.Context(), key, http.StatusTooManyRequests) })
			}
			wg.Wait()

			bill, err := svc.Billing(t.Context(), "sep-test", "original")
			require.NoError(t, err)
			require.Equal(t, tc.wantFee, bill["fee_status"])
			if tc.wantCNY == "" {
				require.Nil(t, bill["gross_cny"])
				return
			}
			require.Equal(t, tc.wantCNY, bill["gross_cny"])
			require.NotEmpty(t, bill["bill_id"])
			if tc.wantCNY == "0.000000" {
				require.Equal(t, "failed", bill["execution_status"])
				require.Equal(t, "2", bill["resource_version"])
				req, err := http.NewRequestWithContext(WithSEPExecution(t.Context(), key.SEP),
					http.MethodPost, "http://mock.test/v1/chat/completions", nil)
				require.NoError(t, err)
				require.Error(t, ClaimSEPUpstreamDispatch(req, 5))
			} else {
				require.Equal(t, "bill_existing", bill["bill_id"])
			}
			var settlements int
			require.NoError(t, repo.db.QueryRow(`SELECT count(*) FROM sep_settlements`).Scan(&settlements))
			require.Zero(t, settlements)
		})
	}
}

func TestSEPChatUntrackedDispatchKeepsFeePending(t *testing.T) {
	key := &APIKey{}
	svc, repo := sepMediaFixture(t, "chat", "sep", key, &Account{ID: 5})
	_, err := repo.db.Exec(`UPDATE sep_executions SET account_id=NULL`)
	require.NoError(t, err)
	key.SEP.chatUntrackedDispatch = new(atomic.Bool)
	req, err := http.NewRequestWithContext(WithSEPExecution(t.Context(), key.SEP),
		http.MethodPost, BuildBedrockURL("us-east-1", "model-test", true), nil)
	require.NoError(t, err)
	require.NoError(t, ClaimSEPUpstreamDispatch(req, 5))
	require.NoError(t, ClaimSEPUpstreamDispatch(req, 5))
	svc.FinishGateway(t.Context(), key, http.StatusTooManyRequests)
	bill, err := svc.Billing(t.Context(), "sep-test", "original")
	require.NoError(t, err)
	require.Equal(t, "pending", bill["fee_status"])
	require.Nil(t, bill["gross_cny"])
}
