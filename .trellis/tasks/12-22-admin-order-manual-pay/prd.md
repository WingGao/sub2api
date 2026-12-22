# Admin Order Manual Payment

## Goal

Enable administrators to manually mark an eligible payment order as paid directly from the Admin Orders list and execute the standard payment success fulfillment workflow (balance credit or subscription assignment, affiliate rebate, audit logs, and email notification), with clear confirmation, auditability, and explicit scoped-key access control.

## Background & Confirmed Facts

- Admin Orders is served at `/admin/orders` by `frontend/src/views/admin/orders/AdminOrdersView.vue` (table actions at L22-L58) backed by `/api/v1/admin/payment/orders` in `backend/internal/server/routes/payment.go:106-115` and `backend/internal/handler/admin/payment_handler.go`.
- Standard payment fulfillment lives in `backend/internal/service/payment_fulfillment.go` (`toPaid` L178-L211, `executeFulfillment` L228-L243), covering balance redemption, subscription assignment/extension, affiliate rebate accrual, `COMPLETED` transition, audit logging, and async notification emails.
- `payment_audit_logs` has a unique index on `(order_id, action)` (`backend/migrations/131_affiliate_rebate_hardening.sql:40-41`), so duplicate audit actions on the same order fail with a constraint error.
- Refund execution skips upstream gateway calls only when `payment_trade_no` is empty (`backend/internal/service/payment_refund.go:360-364`); synthetic trade numbers would break future refunds.
- Scoped admin keys use default-deny explicit route matching in `backend/internal/pkg/adminaccess/catalog.go`, and frontend permission labels encode `_` -> `_u` and `.` -> `_d` (`frontend/src/composables/useAdminAccessKeyPermissions.ts:8`).

## Requirements

### R1. Eligible Order Statuses & Validation
- Manual payment MUST be allowed for orders in statuses: `PENDING`, `EXPIRED`, `CANCELLED`, and `FAILED`.
- Orders in all other statuses (`PAID`, `RECHARGING`, `COMPLETED`, `REFUND_REQUESTED`, `REFUNDING`, `REFUND_PENDING`, `PARTIALLY_REFUNDED`, `REFUNDED`, `REFUND_FAILED`) MUST be rejected with `400 INVALID_STATUS`.
- Non-existent orders MUST return `404 NOT_FOUND`.
- Unsupported `order_type` MUST be rejected before mutating status (`400 INVALID_ORDER_TYPE`); subscription orders missing `subscription_group_id` or `subscription_days` MUST be rejected (`400 INVALID_STATUS`) before mutating status.

### R2. Atomic State Transition & Standard Payment Success Flow
- When `paid_at` is `NULL` (`PENDING`, `EXPIRED`, `CANCELLED`, or `FAILED` with `paid_at == nil`):
  - Atomically update the order to `PAID`, set `paid_at = now`, and clear `failed_at` and `failed_reason`, keeping `pay_amount` and `payment_trade_no` unchanged.
  - Record per-order audit logs in `payment_audit_logs`: `ORDER_RECOVERED` (when transitioning from `EXPIRED`, `CANCELLED`, or `FAILED`) and `ORDER_PAID` with `manual: true`, `previousStatus`, `paidAmount`, and optional `reason`, attributed to the operating admin.
- When `status == FAILED` and `paid_at != nil` (previously paid order whose fulfillment failed):
  - Atomically update `FAILED` -> `PAID` and clear `failed_at` / `failed_reason` while preserving the original `paid_at`, `pay_amount`, and `payment_trade_no`.
  - Record `ORDER_MANUAL_PAID` (without colliding with the existing `ORDER_PAID` unique key on `(order_id, action)`), including `manual: true`, `alreadyPaid: true`, `previousStatus: "FAILED"`, and optional `reason`.
- If a concurrent request changes the order state before the atomic update succeeds, return `409 CONFLICT`.
- Immediately invoke `executeFulfillment(ctx, orderID)` so balance top-up, subscription assignment/extension, affiliate rebate, `COMPLETED` completion, audit logs, and fulfillment email notifications run identically to gateway payment callbacks.
- If `executeFulfillment` fails after transitioning to `PAID`, the order remains marked paid (`paid_at` preserved) and enters `FAILED` with `failed_reason`, allowing subsequent retry; the API returns the fulfillment error.
- Late upstream webhooks arriving after manual payment completion MUST remain idempotent no-ops (no double credit or double subscription extension).

### R3. Admin API, Audit & Scoped Admin Key Permission
- Expose `POST /api/v1/admin/payment/orders/:id/manual-pay` under the authenticated admin payment route group (`adminAuth`, `panelRateLimiter.Global()`, `auditLog`, `AdminComplianceGuard`).
- Accept an optional JSON body `{ "reason": string }` (empty body allowed; `reason` trimmed and bounded in length).
- Register a dedicated global scoped-admin-key permission `payment.manual_pay` in `backend/internal/pkg/adminaccess/catalog.go` mapped exclusively to `POST /payment/orders/:id/manual-pay` (default-off for existing scoped keys; browser admin sessions and legacy full-access keys retain access).
- Add explicit `zh` and `en` translations for `payment.manual_pay` (key `payment_dmanual_upay`) in `frontend/src/i18n/locales/{zh,en}/adminAccessKeys.ts`.
- Add explicit audit action override `admin.payment.orders.manual_pay` in `backend/internal/server/middleware/audit_log.go`.

### R4. Admin Orders List UI & Confirmation UX
- In `frontend/src/views/admin/orders/AdminOrdersView.vue`, show a **Manual Pay** ("手工支付") action button on every order row whose status is `PENDING`, `EXPIRED`, `CANCELLED`, or `FAILED`.
- Clicking the button opens a confirmation modal displaying key order details (Order ID, Order No, User, Order Type, Status, Pay Amount, Credited Amount, and Bonus if present), an extra recovery notice for non-`PENDING` statuses, and an optional remark/reason textarea.
- Prevent duplicate submission while the request is in flight (`submitting` state).
- On success: show success toast, close modal, and reload the order list.
- On error: show localized error message via `extractI18nErrorMessage` and reload the order list so partial transitions (e.g., `PAID` -> `FAILED` on fulfillment error) or concurrent changes are immediately reflected.
- Keep `zh` and `en` i18n keys completely aligned (`payment.admin.*` and `adminAccessKeys.permissions.payment_dmanual_upay`).

## Acceptance Criteria

- [x] `POST /api/v1/admin/payment/orders/:id/manual-pay` transitions `PENDING`, `EXPIRED`, `CANCELLED`, and `FAILED` (both `paid_at == nil` and `paid_at != nil`) balance and subscription orders through `executeFulfillment` to `COMPLETED`, crediting user balance or assigning/extending subscription and accruing affiliate rebates identically to webhook payment success.
- [x] Calling manual pay on `PAID`, `RECHARGING`, `COMPLETED`, or any `REFUND_*` order returns `400 INVALID_STATUS` with no mutation; concurrent status races return `409 CONFLICT`.
- [x] Manual payment does not fabricate `payment_trade_no`, does not overwrite an existing `paid_at` on already-paid `FAILED` orders, and writes non-colliding `payment_audit_logs` entries (`ORDER_PAID` / `ORDER_RECOVERED` / `ORDER_MANUAL_PAID`) with admin operator and optional reason.
- [x] A late webhook callback arriving after manual payment completion is an idempotent no-op and does not double-credit balance or double-extend subscription.
- [x] Scoped admin keys without `payment.manual_pay` receive `403` on `POST /api/v1/admin/payment/orders/:id/manual-pay`; keys explicitly granted `payment.manual_pay` are allowed; `payment.fulfill` does not implicitly grant manual pay.
- [x] Admin Orders list renders the "手工支付" / "Manual Pay" button for `PENDING`, `EXPIRED`, `CANCELLED`, and `FAILED` orders, opens a confirmation dialog showing order details + optional reason input, guards against double clicks, and refreshes the list after completion or failure.
- [x] Backend unit tests, scoped-permission route tests, frontend Vitest tests (including `localeKeyCompleteness.spec.ts`), frontend `typecheck`, and `lint:check` all pass.

## Out of Scope

- Overriding or editing order `pay_amount`, `amount`, or `payment_trade_no` during manual payment.
- Creating brand-new manual orders from scratch without an existing `payment_orders` record.
- Modifying legacy unused components (`AdminOrderTable.vue`, `AdminOrderDetail.vue`) unless explicitly requested later.
- Changing upstream payment gateway status (e.g., cancelling upstream checkout sessions) or changing existing refund gateway logic.
