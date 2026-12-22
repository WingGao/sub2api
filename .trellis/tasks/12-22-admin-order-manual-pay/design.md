# Technical Design: Admin Order Manual Payment

## 1. Architecture & Change Boundary

The manual payment workflow spans 5 tightly bounded touchpoints across backend and frontend without introducing schema migrations or modifying webhook/refund core semantics:

```
AdminOrdersView.vue (Manual Pay button + Confirm Dialog)
  → adminPaymentAPI.manualPayOrder(id, { reason })
    → POST /api/v1/admin/payment/orders/:id/manual-pay
      → [adminAuth (with adminaccess.RouteAllowed) -> panelRateLimiter -> auditLog -> AdminComplianceGuard]
        → admin.PaymentHandler.ManualPayOrder
          → service.PaymentService.AdminManualPayOrder
            → atomic payment_orders update (status -> PAID)
            → payment_audit_logs write (collision-safe)
            → PaymentService.executeFulfillment (existing balance/subscription/rebate/email pipeline)
```

### Explicit Non-Changes
- No DB migration required (`payment_orders` and `payment_audit_logs` already have all necessary columns and indexes).
- `toPaid` remains dedicated to external provider webhooks/queries so webhook idempotency (`alreadyProcessed`) and provider trade-no persistence semantics are untouched.
- `AdminOrderTable.vue` and `AdminOrderDetail.vue` are not mounted by `/admin/orders` and remain out of scope.

## 2. Backend Service Design (`backend/internal/service/payment_fulfillment.go`)

### Types & Signature

```go
type AdminManualPayInput struct {
	Operator string
	Reason   string
}

func (s *PaymentService) AdminManualPayOrder(ctx context.Context, orderID int64, input AdminManualPayInput) (*dbent.PaymentOrder, error)
```

(Returning the reloaded `*dbent.PaymentOrder` lets the handler return fresh order state if needed while remaining easy to test.)

### Pre-Validation
1. Load `o, err := s.entClient.PaymentOrder.Get(ctx, orderID)`:
   - `dbent.IsNotFound(err)` -> `infraerrors.NotFound("NOT_FOUND", "order not found")`.
2. Check status allowlist:
   - Allowed: `OrderStatusPending`, `OrderStatusExpired`, `OrderStatusCancelled`, `OrderStatusFailed`.
   - Any other status -> `infraerrors.BadRequest("INVALID_STATUS", "order cannot be manually marked as paid in current status")`.
3. Validate fulfillment prerequisites *before* mutating DB state:
   - `!isSupportedPaymentOrderType(o.OrderType)` -> `infraerrors.BadRequest("INVALID_ORDER_TYPE", "unsupported order type")`.
   - If `o.OrderType == payment.OrderTypeSubscription && (o.SubscriptionGroupID == nil || o.SubscriptionDays == nil)` -> `infraerrors.BadRequest("INVALID_STATUS", "missing subscription info")`.
4. Normalize metadata:
   - `operator := strings.TrimSpace(input.Operator)` (default `"admin"`).
   - `reason := strings.TrimSpace(input.Reason)` (validated/truncated in handler; max 500 runes).

### Atomic State Transition & Concurrency Safety

Split cleanly on `o.PaidAt == nil` vs `o.PaidAt != nil`:

1. **Unpaid path (`o.PaidAt == nil`)** — covers `PENDING`, `EXPIRED`, `CANCELLED`, and `FAILED` (creation failure):
   ```go
   updated, err := s.entClient.PaymentOrder.Update().
       Where(
           paymentorder.IDEQ(o.ID),
           paymentorder.StatusIn(OrderStatusPending, OrderStatusExpired, OrderStatusCancelled, OrderStatusFailed),
           paymentorder.PaidAtIsNil(),
       ).
       SetStatus(OrderStatusPaid).
       SetPaidAt(now).
       ClearFailedAt().
       ClearFailedReason().
       Save(ctx)
   ```
   - `updated == 0` -> return `infraerrors.Conflict("CONFLICT", "order status changed")`.
   - Notice `SetPayAmount` and `SetPaymentTradeNo` are **not** overwritten: `o.PayAmount` stays accurate for stats/limits and `o.PaymentTradeNo` is not polluted with a fake value that would break `gwRefund`.

2. **Previously paid `FAILED` path (`o.Status == OrderStatusFailed && o.PaidAt != nil`)**:
   ```go
   updated, err := s.entClient.PaymentOrder.Update().
       Where(
           paymentorder.IDEQ(o.ID),
           paymentorder.StatusEQ(OrderStatusFailed),
           paymentorder.PaidAtNotNil(),
       ).
       SetStatus(OrderStatusPaid).
       ClearFailedAt().
       ClearFailedReason().
       Save(ctx)
   ```
   - `updated == 0` -> return `infraerrors.Conflict("CONFLICT", "order status changed")`.
   - Preserves original `o.PaidAt` timestamp.

3. **Guard against corrupt data (`o.PaidAt != nil` on non-`FAILED` status)**:
   - Rejected up front with `infraerrors.BadRequest("INVALID_STATUS", "order is already paid")` so an already-paid order in an unexpected state cannot bypass checks.

### Audit Logging & Unique Index Safety

Because `payment_audit_logs` enforces `UNIQUE (order_id, action)` (`131_affiliate_rebate_hardening.sql:40-41`):
- Common detail map:
  ```go
  detail := map[string]any{
      "manual":          true,
      "previous_status": previousStatus,
      "paidAmount":      o.PayAmount,
  }
  if o.PaymentTradeNo != "" {
      detail["tradeNo"] = o.PaymentTradeNo
  }
  if reason != "" {
      detail["reason"] = reason
  }
  ```
- **When `wasAlreadyPaid == false` (`o.PaidAt == nil`)**:
  - If `previousStatus != OrderStatusPending` and `!s.hasAuditLog(ctx, o.ID, "ORDER_RECOVERED")`:
    write `ORDER_RECOVERED` with `operator` and detail (`manual: true`, `previous_status`, `paidAmount`, `reason`: custom reason or `"admin manual payment after order " + previousStatus`).
  - If `!s.hasAuditLog(ctx, o.ID, "ORDER_PAID")`:
    write `ORDER_PAID` with `operator` and `detail`.
  - Else if `!s.hasAuditLog(ctx, o.ID, "ORDER_MANUAL_PAID")`:
    write `ORDER_MANUAL_PAID` with `operator` and `detail`.
- **When `wasAlreadyPaid == true` (`FAILED` with `o.PaidAt != nil`)**:
  - Set `detail["already_paid"] = true`.
  - Write `ORDER_MANUAL_PAID` if `!s.hasAuditLog(ctx, o.ID, "ORDER_MANUAL_PAID")` (or `ORDER_PAID` if absent). If `ORDER_MANUAL_PAID` already exists from a prior failed manual attempt, log via `slog.Info` instead of tripping the unique index.

### Fulfillment Execution
- Call `if err := s.executeFulfillment(ctx, o.ID); err != nil { return nil, err }`.
- Reload and return the updated order (`s.entClient.PaymentOrder.Get(ctx, o.ID)`).
- Late webhooks: after `AdminManualPayOrder` sets status to `PAID` -> `COMPLETED`, any subsequent `toPaid` call gets `c == 0` and falls into `alreadyProcessed` -> returns `nil` without double fulfillment.

## 3. HTTP Contract, Auth & Audit

### Endpoint
- Method & Path: `POST /api/v1/admin/payment/orders/:id/manual-pay`
- Middleware stack (inherited from `adminGroup` in `backend/internal/server/routes/payment.go:92-96`):
  - `adminAuth` (JWT admin / legacy full-access key / scoped key with `payment.manual_pay`)
  - `panelRateLimiter.Global()` (also applies heavy RPM to non-GET scoped key writes automatically)
  - `auditLog` (records full system audit log entry with actor user ID/email/IP/body)
  - `AdminComplianceGuard`
- Request Body (optional JSON):
  ```json
  {
    "reason": "线下银行转账已核实"
  }
  ```
  - Empty body (`io.EOF`) is treated as valid `{}` (consistent with simple POST calls).
  - Non-empty invalid JSON returns `400 Bad Request`.
  - `len([]rune(strings.TrimSpace(req.Reason))) > 500` returns `400 INVALID_INPUT`.
- Operator formatting in Handler:
  - Extract `subject, ok := middleware.GetAuthSubjectFromContext(c)`: if `ok && subject.UserID > 0`, use `fmt.Sprintf("admin:%d", subject.UserID)`, otherwise `"admin"`.
- Response (`200 OK`):
  ```json
  {
    "code": 0,
    "message": "success",
    "data": {
      "message": "manual payment completed",
      "order": { ...AdminPaymentOrderResult }
    }
  }
  ```

### Scoped Admin Access Permission (`backend/internal/pkg/adminaccess/catalog.go`)
- Add global permission:
  ```go
  {Permission{"payment.manual_pay", "手工标记支付订单为已支付并履约", "财务", "global"}, []string{"POST /payment/orders/:id/manual-pay"}},
  ```
- Frontend i18n key (`useAdminAccessKeyPermissions.ts` replaces `_` -> `_u`, `.` -> `_d`):
  - `payment_dmanual_upay` in both `frontend/src/i18n/locales/zh/adminAccessKeys.ts` and `frontend/src/i18n/locales/en/adminAccessKeys.ts`.

### System Audit Action Override (`backend/internal/server/middleware/audit_log.go`)
- Add `"POST /api/v1/admin/payment/orders/:id/manual-pay": "admin.payment.orders.manual_pay"` to `auditActionOverrides`.

## 4. Frontend Design (`frontend/src/views/admin/orders/AdminOrdersView.vue`)

### API Layer (`frontend/src/api/admin/payment.ts`)
- Add:
  ```ts
  export interface ManualPayOrderRequest {
    reason?: string
  }

  export interface ManualPayOrderResponse {
    message: string
    order?: PaymentOrder
  }

  manualPayOrder(id: number, data?: ManualPayOrderRequest) {
    return apiClient.post<ManualPayOrderResponse>(`/admin/payment/orders/${id}/manual-pay`, data ?? {})
  }
  ```

### Helper (`frontend/src/components/payment/orderUtils.ts`)
- Centralize status eligibility check alongside `canRefund`:
  ```ts
  const MANUAL_PAYABLE_STATUSES = ['PENDING', 'EXPIRED', 'CANCELLED', 'FAILED']

  export function canManualPay(status: string): boolean {
    return MANUAL_PAYABLE_STATUSES.includes(status)
  }
  ```

### View & Confirmation Modal (`AdminOrdersView.vue`)
- Table actions column (`#actions="{ row }"`):
  - Render green action button when `canManualPay(row.status)`:
    - Icon `check`, text `t('payment.admin.manualPay')`.
    - Click opens confirmation modal (`openManualPayDialog(row)`).
- Confirmation Modal (reusing `BaseDialog` with `width="normal"`, matching `AdminRefundDialog` visual language):
  - Displays summary card: Order ID (`#id`), Out Trade No, User (`user_email || user_name || '#' + user_id`), Order Type (`balanceOrder` / `subscriptionOrder`), Current Status (`OrderStatusBadge`), Pay Amount (order currency), Credited Amount (USD) + Bonus if `> 0`.
  - If `status !== 'PENDING'`, displays a subtle amber info banner explaining that confirming will recover the `EXPIRED`/`CANCELLED`/`FAILED` order and execute fulfillment (credit balance or assign subscription).
  - Optional `textarea` (`maxlength="500"`, `rows="3"`) for admin remark (`reason`), trimmed before sending.
  - Footer buttons: Cancel (disabled while submitting) and Confirm Manual Pay (`bg-emerald-600`, disabled while submitting, shows processing text).
  - On submit:
    - Calls `adminPaymentAPI.manualPayOrder(order.id, reason ? { reason } : undefined)`.
    - On success: `appStore.showSuccess(t('payment.admin.manualPaySuccess'))`, close modal, `await loadOrders()`.
    - On error: `appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error')))`, `await loadOrders()` (syncs UI if order transitioned to `FAILED` or was concurrently updated).

## 5. Trade-offs & Rollback

- **Trade-off (no fake `payment_trade_no`)**: Keeping `payment_trade_no` empty when not previously set ensures later refunds cleanly skip gateway calls (`REFUND_NO_TRADE_NO`) while still deducting balance/subscription locally. If an order already had a pre-created provider trade no (e.g., Stripe PaymentIntent created at checkout), preserving it avoids data loss, though admins refunding an offline-paid Stripe order should be aware that `gwRefund` would hit Stripe if `payment_trade_no` is non-empty (documented as known behavior; refund flow is out of scope).
- **Trade-off (`FAILED` + `paid_at != nil`)**: Allowing manual pay on already-paid `FAILED` orders ensures admins never get stuck on any `FAILED` row in the table (where `paid_at` is not a table column), while `executeFulfillment`'s existing idempotency guarantees no double-credit.
- **Rollback**: Purely additive endpoint, permission entry, and UI button/modal; rolling back reverts cleanly with zero schema rollback.
