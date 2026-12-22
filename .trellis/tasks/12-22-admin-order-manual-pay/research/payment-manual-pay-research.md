# Research: Admin Order Manual Payment

Date: 2026-12-22
Task: `.trellis/tasks/12-22-admin-order-manual-pay`

## 1. Existing Payment Success & Fulfillment Flow

- Entry point for provider payment confirmation: `backend/internal/service/payment_fulfillment.go`
  - `toPaid` (L178-L211): atomically updates `payment_orders` where `status IN (PENDING, CANCELLED, EXPIRED)` -> `status = PAID`, `pay_amount`, `payment_trade_no`, `paid_at = now`, clears `failed_at`/`failed_reason`. Writes `ORDER_RECOVERED` (for `CANCELLED`/`EXPIRED`) and `ORDER_PAID`, then calls `executeFulfillment(ctx, o.ID)`.
  - `executeFulfillment` (L228-L243): dispatches by `order_type`:
    - `balance` -> `ExecuteBalanceFulfillment` (L267-L296) -> acquires lease (`RECHARGING`), idempotently creates & redeems `RechargeCode` (`doBalance`, L399-L442), applies affiliate rebate (`applyAffiliateRebateForOrder`, L705-L780), marks `COMPLETED` + `RECHARGE_SUCCESS` + async email notification (`markCompleted`, L444-L473).
    - `subscription` -> `ExecuteSubscriptionFulfillment` (L552-L581) -> acquires lease (`RECHARGING`), validates active group, transactionally assigns/extends subscription with `SUBSCRIPTION_ASSIGNED` audit idempotency + cache invalidation (`doSub` / `ensurePaymentSubscriptionAssigned`, L583-L674), applies affiliate rebate, marks `COMPLETED` + `SUBSCRIPTION_SUCCESS` + async email notification.
    - Unsupported order types are rejected (`isSupportedPaymentOrderType`, L245-L247).
  - Failure path: `markFailed` (L891-L912) transitions `RECHARGING` -> `FAILED` with `failed_at`, `failed_reason`, and `FULFILLMENT_FAILED` audit log.
  - Existing retry path: `RetryFulfillment` (L914-L936) requires `o.PaidAt != nil` and `status IN (FAILED, PAID, RECHARGING)`.

## 2. Where `FAILED` Status Can Originate

All write sites for `OrderStatusFailed`:
1. `CreateOrder` (`backend/internal/service/payment_order.go:115`): upstream `invokeProvider` failed before payment -> `status = FAILED`, `paid_at = nil`.
2. `rejectUnsupportedOrderType` (`backend/internal/service/payment_fulfillment.go:256`): unsupported `order_type` -> `status = FAILED`, `paid_at != nil`.
3. `markFailed` (`backend/internal/service/payment_fulfillment.go:905`): fulfillment failed after payment -> `status = FAILED`, `paid_at != nil`.

Implication: `FAILED` has two sub-states (`paid_at == nil` vs `paid_at != nil`). Both must be handled cleanly without overwriting an existing `paid_at` or colliding with existing `ORDER_PAID` audit rows.

## 3. Critical Database & Refund Invariants

1. **Unique index on `payment_audit_logs(order_id, action)`** (`backend/migrations/131_affiliate_rebate_hardening.sql:40-41`):
   - `CREATE UNIQUE INDEX IF NOT EXISTS idx_payment_audit_logs_order_action_uniq ON payment_audit_logs(order_id, action);`
   - Duplicate `(order_id, action)` inserts fail with a constraint error!
   - Therefore, audit log writes must guard with `hasAuditLog` or use a distinct action (`ORDER_MANUAL_PAID`) when `ORDER_PAID` already exists (e.g., `FAILED` orders with `paid_at != nil`).
2. **Refund interaction with `payment_trade_no`** (`backend/internal/service/payment_refund.go:360-364`):
   - `gwRefund` skips calling the upstream gateway when `p.Order.PaymentTradeNo == ""`.
   - Fabricating a dummy trade number like `"MANUAL_..."` would cause subsequent admin refunds to call upstream Alipay/Wxpay/Stripe APIs with an invalid trade number and fail.
   - Therefore, manual payment MUST NOT fabricate a synthetic `payment_trade_no`; preserve existing `o.PaymentTradeNo` untouched.
3. **Dashboard & Daily Limits**:
   - `GetDashboardStats` (`backend/internal/service/payment_stats.go:27-34`) queries `status IN (COMPLETED, PAID, RECHARGING)` and `paid_at >= since`.
   - `checkDailyLimit` (`backend/internal/service/payment_order.go:341`) queries `status IN (PAID, RECHARGING, COMPLETED)` and `paid_at >= todayStartUTC`.
   - Preserving `o.PayAmount` and setting `paid_at` ensures manual-paid orders automatically flow into stats and daily limits.

## 4. Routing, Auth, Permissions & Audit Middleware

- Admin payment routes: `backend/internal/server/routes/payment.go:90-116`
  - Group `/api/v1/admin/payment` uses `adminAuth`, `panelRateLimiter.Global()`, `auditLog`, `AdminComplianceGuard`.
  - Existing order endpoints: `GET ""`, `GET "/:id"`, `POST "/:id/cancel"`, `POST "/:id/retry"`, `POST "/:id/refund"`, `POST "/:id/refund/query"`.
- Scoped Admin Keys: `backend/internal/pkg/adminaccess/catalog.go:59-64`
  - Explicit route-to-permission allowlist (`RouteAllowed`, L94-L124); new routes are default-denied for scoped keys until registered.
  - Existing payment permissions: `payment.read`, `payment.cancel`, `payment.fulfill`, `payment.refund`, `payment.plans.read`, `payment.plans.write`.
  - Frontend i18n key encoding (`frontend/src/composables/useAdminAccessKeyPermissions.ts:8`):
    `permission.id.replace(/_/g, '_u').replace(/\./g, '_d')`
    -> `payment.manual_pay` maps to `payment_dmanual_upay` in `frontend/src/i18n/locales/{zh,en}/adminAccessKeys.ts`.
- System Audit Log: `backend/internal/server/middleware/audit_log.go:128-148`
  - Automatically records all `POST` requests under `/api/v1/admin/payment`; `auditActionOverrides` can map `POST /api/v1/admin/payment/orders/:id/manual-pay` -> `admin.payment.orders.manual_pay`.
- Admin handler actor extraction: `middleware.GetAuthSubjectFromContext(c)` returns `AuthSubject{UserID}` (`backend/internal/server/middleware/auth_subject.go:12-19`).

## 5. Frontend Order List & i18n

- Live routed view for `/admin/orders` (`frontend/src/router/index.ts:716-727`): `frontend/src/views/admin/orders/AdminOrdersView.vue`.
  - Uses `OrderTable` (`frontend/src/components/payment/OrderTable.vue`) with `#actions="{ row }"` slot, inline `BaseDialog` for order detail, and `AdminRefundDialog`.
  - Note: `AdminOrderTable.vue` and `AdminOrderDetail.vue` are legacy components only imported in `orderCurrencyDisplay.spec.ts`, not routed.
- Admin payment API client: `frontend/src/api/admin/payment.ts`.
- Order types: `frontend/src/types/payment.ts`.
- Locale files: `frontend/src/i18n/locales/zh/misc.ts` (`payment.admin`), `frontend/src/i18n/locales/en/misc.ts` (`payment.admin`), plus `adminAccessKeys.ts` (zh/en).
- i18n completeness test (`frontend/src/i18n/__tests__/localeKeyCompleteness.spec.ts`) enforces strict key parity between `zh` and `en` and verifies every static `t(...)` key exists in both locales.

## 6. Relevant Specs

- `.trellis/spec/guides/cross-layer-thinking-guide.md`
- `.trellis/spec/guides/code-reuse-thinking-guide.md`
- `.trellis/spec/backend/index.md` / `.trellis/spec/frontend/index.md` (currently placeholder indexes)
