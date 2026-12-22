# Implementation Plan: Admin Order Manual Payment

## Ordered Implementation Checklist

### Step 1: Backend Service (`backend/internal/service/payment_fulfillment.go`)
- [x] Add `AdminManualPayInput` struct and `AdminManualPayOrder(ctx context.Context, orderID int64, input AdminManualPayInput) (*dbent.PaymentOrder, error)`.
- [x] Implement status allowlist (`PENDING`, `EXPIRED`, `CANCELLED`, `FAILED`), `order_type` & subscription field pre-validation.
- [x] Implement atomic Ent update for both unpaid (`paid_at IS NULL`) and already-paid `FAILED` (`paid_at IS NOT NULL`) paths without modifying `pay_amount` or `payment_trade_no`.
- [x] Implement unique-index-safe audit log writes (`ORDER_RECOVERED`, `ORDER_PAID`, `ORDER_MANUAL_PAID`).
- [x] Invoke `s.executeFulfillment(ctx, o.ID)` and return reloaded order.

### Step 2: Backend Handler, Route, Permission Catalog & Audit Override
- [x] `backend/internal/handler/admin/payment_handler.go`: add `AdminManualPayOrderRequest` and `ManualPayOrder(c *gin.Context)` (optional JSON body, max 500-rune `reason`, admin actor extraction via `middleware.GetAuthSubjectFromContext(c)`).
- [x] `backend/internal/server/routes/payment.go`: register `adminOrders.POST("/:id/manual-pay", adminPaymentHandler.ManualPayOrder)`.
- [x] `backend/internal/pkg/adminaccess/catalog.go`: register global permission `payment.manual_pay` for `POST /payment/orders/:id/manual-pay`.
- [x] `backend/internal/server/middleware/audit_log.go`: register `"POST /api/v1/admin/payment/orders/:id/manual-pay": "admin.payment.orders.manual_pay"` in `auditActionOverrides`.

### Step 3: Frontend API, Utility, View & i18n
- [x] `frontend/src/components/payment/orderUtils.ts`: export `canManualPay(status: string): boolean`.
- [x] `frontend/src/api/admin/payment.ts`: add `ManualPayOrderRequest`, `ManualPayOrderResponse`, and `adminPaymentAPI.manualPayOrder`.
- [x] `frontend/src/views/admin/orders/AdminOrdersView.vue`: add "手工支付" button in `#actions="{ row }"` and confirmation `BaseDialog` with order summary + recovery warning + optional reason textarea + double-submit guard + refresh on both success and error.
- [x] `frontend/src/i18n/locales/zh/misc.ts` and `frontend/src/i18n/locales/en/misc.ts`: add `payment.admin.manualPay*` keys.
- [x] `frontend/src/i18n/locales/zh/adminAccessKeys.ts` and `frontend/src/i18n/locales/en/adminAccessKeys.ts`: add `permissions.payment_dmanual_upay`.

### Step 4: Tests
- [x] `backend/internal/service/payment_fulfillment_test.go`: unit tests covering:
  - `PENDING` balance order (with bonus & affiliate rebate) -> `COMPLETED`, balance credited, audit logs recorded, `payment_trade_no` unchanged.
  - `PENDING` subscription order -> `COMPLETED`, subscription assigned/extended, audit logs recorded.
  - `EXPIRED` and `CANCELLED` recovery -> `COMPLETED`, `ORDER_RECOVERED` + `ORDER_PAID` recorded.
  - `FAILED` (`paid_at == nil`) -> `paid_at` set, `COMPLETED`, `ORDER_RECOVERED` + `ORDER_PAID` recorded.
  - `FAILED` (`paid_at != nil`) -> original `paid_at` preserved, `ORDER_MANUAL_PAID` recorded without unique-key error, fulfillment completes idempotently without double-credit.
  - Rejected statuses (`PAID`, `RECHARGING`, `COMPLETED`, `REFUNDED`, `REFUND_REQUESTED`) -> `INVALID_STATUS`.
  - Unsupported `order_type` / missing subscription info -> rejected before mutating status.
  - Fulfillment failure after marking paid -> order ends in `FAILED` with `paid_at != nil`, retryable via `RetryFulfillment`.
  - Late webhook after manual payment -> idempotent no-op, no double credit.
- [x] `backend/internal/handler/admin/payment_handler_test.go`: handler tests for invalid ID, empty body, JSON reason validation (`> 500` chars), and invalid JSON.
- [x] `backend/internal/pkg/adminaccess/policy_test.go`: verify `payment.manual_pay` default-deny, `payment.fulfill` does not grant manual pay, and explicit `payment.manual_pay` allows `POST /api/v1/admin/payment/orders/:id/manual-pay`.
- [x] `frontend/src/views/admin/orders/__tests__/AdminOrdersView.manualPay.spec.ts`: test button visibility by status, confirmation modal content & optional reason submission, API call payload, loading guard, and list refresh on success and failure.

## Validation Commands

### Backend
```bash
cd backend
go test -tags=unit ./internal/service/... -run "TestAdminManualPay|TestPaymentNotification|TestRetryFulfillment"
go test -tags=unit ./internal/handler/admin/... ./internal/pkg/adminaccess/... ./internal/server/routes/... ./internal/server/middleware/...
```

### Frontend
```bash
pnpm --dir frontend run check:i18n
pnpm --dir frontend exec vitest run src/views/admin/orders/__tests__/AdminOrdersView.manualPay.spec.ts src/components/admin/payment/__tests__/orderCurrencyDisplay.spec.ts
pnpm --dir frontend run typecheck
pnpm --dir frontend run lint:check
```

## Risky Files & Rollback Points

| File | Risk | Mitigation / Rollback |
|---|---|---|
| `backend/internal/service/payment_fulfillment.go` | Financial fulfillment & audit unique constraint | Keep `toPaid` untouched; isolate new logic in `AdminManualPayOrder`; test unique index & idempotency explicitly |
| `backend/internal/pkg/adminaccess/catalog.go` | Privilege escalation if bound to wrong permission | Bind exclusively to new `payment.manual_pay` permission; add unit test verifying `payment.fulfill` is denied |
| `frontend/src/i18n/locales/{zh,en}/*` | `check:i18n` build failure on key mismatch | Add identical leaf keys to `zh` and `en` simultaneously and run `pnpm --dir frontend run check:i18n` |

## Pre-Start Gate
- [x] `prd.md`, `design.md`, `implement.md`, and `research/payment-manual-pay-research.md` created and reviewed.
- [x] User explicitly approves this planning summary before running `python ./.trellis/scripts/task.py start 12-22-admin-order-manual-pay`.
