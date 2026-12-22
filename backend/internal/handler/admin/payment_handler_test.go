package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/ent/enttest"
	"github.com/Wei-Shaw/sub2api/internal/payment"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

func TestSanitizeAdminPaymentOrderForResponseAddsCurrency(t *testing.T) {
	now := time.Now()
	order := &dbent.PaymentOrder{
		ID:          1,
		UserID:      2,
		Amount:      100,
		PayAmount:   108,
		FeeRate:     8,
		OutTradeNo:  "sub2_202606250001",
		PaymentType: "stripe",
		OrderType:   "subscription",
		Status:      "COMPLETED",
		ExpiresAt:   now,
		CreatedAt:   now,
		UpdatedAt:   now,
		ProviderSnapshot: map[string]any{
			"schema_version": 2,
			"currency":       "USD",
		},
	}

	got := sanitizeAdminPaymentOrderForResponse(order)
	if got == nil {
		t.Fatal("expected sanitized order")
	}
	if got.Currency != "USD" {
		t.Fatalf("expected currency USD, got %q", got.Currency)
	}

	body, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal sanitized order: %v", err)
	}
	if strings.Contains(string(body), "provider_snapshot") {
		t.Fatalf("expected provider_snapshot to be omitted, got %s", string(body))
	}
}

func TestAdminSubscriptionPlansForResponseIncludesCompositeGroupInfo(t *testing.T) {
	weekly := 25.0
	now := time.Now()
	plans := []*dbent.SubscriptionPlan{
		{
			ID:           11,
			GroupID:      7,
			Name:         "All models",
			Description:  "Composite access",
			Price:        19.99,
			Currency:     "CNY",
			ValidityDays: 30,
			ValidityUnit: "days",
			Features:     "OpenAI\nClaude\nGemini\nGrok",
			ProductName:  "Sub2API",
			ForSale:      true,
			SortOrder:    1,
			CreatedAt:    now,
			UpdatedAt:    now,
		},
	}
	groupInfo := map[int64]service.PlanGroupInfo{
		7: {
			Platform:       service.PlatformComposite,
			Name:           "Bucket 2 composite",
			RateMultiplier: 1.5,
			WeeklyLimitUSD: &weekly,
			ModelScopes:    []string{"openai", "claude", "gemini", "grok"},
		},
	}

	got := adminSubscriptionPlansForResponse(plans, groupInfo)

	if len(got) != 1 {
		t.Fatalf("expected one plan, got %d", len(got))
	}
	if got[0].GroupPlatform != service.PlatformComposite {
		t.Fatalf("expected composite group platform, got %q", got[0].GroupPlatform)
	}
	if got[0].GroupName != "Bucket 2 composite" {
		t.Fatalf("expected group name to be included, got %q", got[0].GroupName)
	}
	if got[0].WeeklyLimitUSD == nil || *got[0].WeeklyLimitUSD != weekly {
		t.Fatalf("expected weekly limit to be included, got %#v", got[0].WeeklyLimitUSD)
	}
	if strings.Join(got[0].ModelScopes, ",") != "openai,claude,gemini,grok" {
		t.Fatalf("expected model scopes to be preserved, got %#v", got[0].ModelScopes)
	}
	// 投影必须保留 ent 原始响应的全部套餐字段：currency 丢失曾导致编辑保存时
	// 静默清空套餐货币（PlanEditDialog 回传空串 → SetCurrency("")）。
	if got[0].Currency != "CNY" {
		t.Fatalf("expected currency to be preserved, got %q", got[0].Currency)
	}
	if !got[0].CreatedAt.Equal(now) || !got[0].UpdatedAt.Equal(now) {
		t.Fatalf("expected created_at/updated_at to be preserved, got %v / %v", got[0].CreatedAt, got[0].UpdatedAt)
	}
}

type manualPayHandlerGroupRepoStub struct {
	service.GroupRepository
	group *service.Group
}

func (r *manualPayHandlerGroupRepoStub) GetByID(_ context.Context, _ int64) (*service.Group, error) {
	return r.group, nil
}

type manualPayHandlerUserSubRepoStub struct {
	service.UserSubscriptionRepository
	subs map[string]*service.UserSubscription
	byID map[int64]*service.UserSubscription
}

func (r *manualPayHandlerUserSubRepoStub) GetByID(_ context.Context, id int64) (*service.UserSubscription, error) {
	if r.byID != nil {
		if sub, ok := r.byID[id]; ok {
			return sub, nil
		}
	}
	return nil, service.ErrSubscriptionNotFound
}

func (r *manualPayHandlerUserSubRepoStub) GetByUserIDAndGroupID(_ context.Context, userID, groupID int64) (*service.UserSubscription, error) {
	if r.subs != nil {
		if sub, ok := r.subs[fmt.Sprintf("%d:%d", userID, groupID)]; ok {
			return sub, nil
		}
	}
	return nil, service.ErrSubscriptionNotFound
}

func (r *manualPayHandlerUserSubRepoStub) Create(_ context.Context, sub *service.UserSubscription) error {
	if r.subs == nil {
		r.subs = map[string]*service.UserSubscription{}
	}
	if r.byID == nil {
		r.byID = map[int64]*service.UserSubscription{}
	}
	sub.ID = int64(len(r.subs) + 1)
	cp := *sub
	r.subs[fmt.Sprintf("%d:%d", sub.UserID, sub.GroupID)] = &cp
	r.byID[sub.ID] = &cp
	return nil
}

func newAdminPaymentHandlerTestClient(t *testing.T) *dbent.Client {
	t.Helper()
	dbName := fmt.Sprintf(
		"file:%s?mode=memory&cache=shared",
		strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()),
	)
	db, err := sql.Open("sqlite", dbName)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec("PRAGMA foreign_keys = ON")
	require.NoError(t, err)
	drv := entsql.OpenDB(dialect.SQLite, db)
	client := enttest.NewClient(t, enttest.WithOptions(dbent.Driver(drv)))
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.ExecContext(context.Background(), "CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_audit_logs_order_action_uniq ON payment_audit_logs(order_id, action)")
	require.NoError(t, err)
	return client
}

func TestPaymentHandlerManualPayOrderValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewPaymentHandler(nil, nil)
	r := gin.New()
	r.POST("/api/v1/admin/payment/orders/:id/manual-pay", h.ManualPayOrder)

	t.Run("invalid_order_id", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payment/orders/not-a-number/manual-pay", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("invalid_json", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payment/orders/12/manual-pay", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("reason_too_long", func(t *testing.T) {
		payload, err := json.Marshal(map[string]string{
			"reason": strings.Repeat("备", service.MaxAdminManualPayReasonLength+1),
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payment/orders/12/manual-pay", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusBadRequest, w.Code)
		var resp map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, "INVALID_INPUT", resp["reason"])
	})
}

func TestPaymentHandlerManualPayOrderEmptyBodyAndReason(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	client := newAdminPaymentHandlerTestClient(t)

	groupRepo := &manualPayHandlerGroupRepoStub{
		group: &service.Group{ID: 7, Status: payment.EntityStatusActive, SubscriptionType: service.SubscriptionTypeSubscription},
	}
	subRepo := &manualPayHandlerUserSubRepoStub{}
	subSvc := service.NewSubscriptionService(groupRepo, subRepo, nil, nil, nil)
	paymentSvc := service.NewPaymentService(client, nil, nil, nil, subSvc, nil, nil, groupRepo, nil)
	h := NewPaymentHandler(paymentSvc, nil)

	createPendingSubOrder := func(t *testing.T, suffix string) *dbent.PaymentOrder {
		t.Helper()
		user, err := client.User.Create().
			SetEmail("handler-manual-" + suffix + "@example.com").
			SetPasswordHash("hash").
			SetUsername("handler-manual-" + suffix).
			Save(ctx)
		require.NoError(t, err)
		order, err := client.PaymentOrder.Create().
			SetUserID(user.ID).
			SetUserEmail(user.Email).
			SetUserName(user.Username).
			SetAmount(30).
			SetPayAmount(30).
			SetFeeRate(0).
			SetRechargeCode("PAY-H-" + suffix).
			SetOutTradeNo("sub2_h_" + suffix).
			SetPaymentType(payment.TypeAlipay).
			SetPaymentTradeNo("").
			SetOrderType(payment.OrderTypeSubscription).
			SetPlanID(1).
			SetSubscriptionGroupID(7).
			SetSubscriptionDays(30).
			SetStatus(service.OrderStatusPending).
			SetExpiresAt(time.Now().Add(time.Hour)).
			SetClientIP("127.0.0.1").
			SetSrcHost("api.example.com").
			Save(ctx)
		require.NoError(t, err)
		return order
	}

	t.Run("empty_body_succeeds_with_default_admin_operator", func(t *testing.T) {
		order := createPendingSubOrder(t, "empty")
		r := gin.New()
		r.POST("/api/v1/admin/payment/orders/:id/manual-pay", h.ManualPayOrder)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payment/orders/"+strconv.FormatInt(order.ID, 10)+"/manual-pay", nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		var resp struct {
			Code int `json:"code"`
			Data struct {
				Message string                  `json:"message"`
				Order   AdminPaymentOrderResult `json:"order"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		require.Equal(t, 0, resp.Code)
		require.Equal(t, "manual payment completed", resp.Data.Message)
		require.Equal(t, service.OrderStatusCompleted, resp.Data.Order.Status)

		logs, err := paymentSvc.GetOrderAuditLogs(ctx, order.ID)
		require.NoError(t, err)
		foundPaid := false
		for _, l := range logs {
			if l.Action == "ORDER_PAID" {
				foundPaid = true
				require.Equal(t, "admin", l.Operator)
			}
		}
		require.True(t, foundPaid)
	})

	t.Run("json_reason_and_actor_from_auth_subject", func(t *testing.T) {
		order := createPendingSubOrder(t, "reason")
		r := gin.New()
		r.Use(func(c *gin.Context) {
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 42})
			c.Next()
		})
		r.POST("/api/v1/admin/payment/orders/:id/manual-pay", h.ManualPayOrder)

		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/payment/orders/"+strconv.FormatInt(order.ID, 10)+"/manual-pay", strings.NewReader(`{"reason":"  bank transfer checked  "}`))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())

		logs, err := paymentSvc.GetOrderAuditLogs(ctx, order.ID)
		require.NoError(t, err)
		foundPaid := false
		for _, l := range logs {
			if l.Action == "ORDER_PAID" {
				foundPaid = true
				require.Equal(t, "admin:42", l.Operator)
				require.Contains(t, l.Detail, `"reason":"bank transfer checked"`)
			}
		}
		require.True(t, foundPaid)
	})
}
