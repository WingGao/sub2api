import { beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { flushPromises, mount } from '@vue/test-utils'

import AdminOrdersView from '../AdminOrdersView.vue'
import type { OrderStatus, PaymentOrder } from '@/types/payment'

const { mockGetOrders, mockManualPayOrder, mockShowSuccess, mockShowError } = vi.hoisted(() => ({
  mockGetOrders: vi.fn(),
  mockManualPayOrder: vi.fn(),
  mockShowSuccess: vi.fn(),
  mockShowError: vi.fn(),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key,
    }),
  }
})

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({
    showSuccess: mockShowSuccess,
    showError: mockShowError,
  }),
}))

vi.mock('@/api/admin/payment', () => {
  const api = {
    getOrders: mockGetOrders,
    getOrder: vi.fn(),
    cancelOrder: vi.fn(),
    retryRecharge: vi.fn(),
    manualPayOrder: mockManualPayOrder,
    refundOrder: vi.fn(),
    queryRefund: vi.fn(),
  }
  return {
    adminPaymentAPI: api,
    default: api,
  }
})

const AppLayoutStub = defineComponent({
  name: 'AppLayout',
  template: '<div><slot /></div>',
})

const OrderTableStub = defineComponent({
  name: 'OrderTable',
  props: {
    orders: {
      type: Array,
      default: () => [],
    },
    loading: Boolean,
    showUser: Boolean,
  },
  template: `
    <div data-testid="order-table">
      <div v-for="row in orders" :key="row.id" :data-order-id="row.id" :data-status="row.status">
        <slot name="actions" :row="row" />
      </div>
    </div>
  `,
})

const BaseDialogStub = defineComponent({
  name: 'BaseDialog',
  props: {
    show: Boolean,
    title: String,
    width: String,
    closeOnEscape: Boolean,
    showCloseButton: Boolean,
  },
  emits: ['close'],
  template: `
    <div v-if="show" data-testid="base-dialog" :data-title="title">
      <slot />
      <slot name="footer" />
    </div>
  `,
})

const OrderStatusBadgeStub = defineComponent({
  name: 'OrderStatusBadge',
  props: {
    status: String,
  },
  template: '<span data-testid="status-badge">{{ status }}</span>',
})

function makeOrder(overrides: Partial<PaymentOrder> = {}): PaymentOrder {
  return {
    id: 101,
    user_id: 7,
    user_email: 'buyer@example.com',
    amount: 120,
    pay_amount: 100,
    bonus_amount: 20,
    currency: 'CNY',
    fee_rate: 0,
    payment_type: 'alipay',
    out_trade_no: 'sub2_202612220001',
    status: 'PENDING',
    order_type: 'balance',
    created_at: '2026-12-22T10:00:00Z',
    expires_at: '2026-12-22T10:30:00Z',
    refund_amount: 0,
    ...overrides,
  }
}

async function mountView(orders: PaymentOrder[]) {
  mockGetOrders.mockResolvedValue({
    data: {
      items: orders,
      total: orders.length,
    },
  })

  const wrapper = mount(AdminOrdersView, {
    global: {
      stubs: {
        AppLayout: AppLayoutStub,
        OrderTable: OrderTableStub,
        BaseDialog: BaseDialogStub,
        OrderStatusBadge: OrderStatusBadgeStub,
        AdminRefundDialog: true,
        Pagination: true,
        Select: true,
        Icon: true,
      },
    },
  })

  await flushPromises()
  return wrapper
}

describe('AdminOrdersView manual pay', () => {
  beforeEach(() => {
    vi.clearAllMocks()
  })

  it('shows the manual pay button only for PENDING, EXPIRED, CANCELLED, and FAILED orders', async () => {
    const allStatuses: OrderStatus[] = [
      'PENDING',
      'PAID',
      'RECHARGING',
      'COMPLETED',
      'EXPIRED',
      'CANCELLED',
      'FAILED',
      'REFUND_REQUESTED',
      'REFUNDING',
      'REFUND_PENDING',
      'PARTIALLY_REFUNDED',
      'REFUNDED',
      'REFUND_FAILED',
    ]
    const expectedVisible = new Set<OrderStatus>(['PENDING', 'EXPIRED', 'CANCELLED', 'FAILED'])

    const wrapper = await mountView(
      allStatuses.map((status, idx) => makeOrder({ id: idx + 1, status })),
    )

    for (const status of allStatuses) {
      const row = wrapper.find(`[data-status="${status}"]`)
      const manualBtn = row.findAll('button').find(btn => btn.text().includes('payment.admin.manualPay'))
      expect(Boolean(manualBtn), `status=${status}`).toBe(expectedVisible.has(status))
    }
  })

  it('renders order details and recovery warning in the confirmation dialog', async () => {
    const pendingOrder = makeOrder({ id: 1, status: 'PENDING', bonus_amount: 20 })
    const expiredOrder = makeOrder({
      id: 2,
      status: 'EXPIRED',
      order_type: 'subscription',
      currency: 'USD',
      amount: 19.99,
      pay_amount: 19.99,
      bonus_amount: 0,
      user_email: undefined,
      user_name: 'sub-user',
    })

    const wrapper = await mountView([pendingOrder, expiredOrder])

    // Open for PENDING order
    const pendingBtn = wrapper
      .find('[data-order-id="1"]')
      .findAll('button')
      .find(btn => btn.text().includes('payment.admin.manualPay'))
    await pendingBtn!.trigger('click')

    let dialog = wrapper.find('[data-testid="base-dialog"][data-title="payment.admin.manualPayTitle"]')
    expect(dialog.exists()).toBe(true)
    expect(dialog.text()).toContain('#1')
    expect(dialog.text()).toContain('sub2_202612220001')
    expect(dialog.text()).toContain('buyer@example.com')
    expect(dialog.text()).toContain('payment.admin.balanceOrder')
    expect(dialog.text()).toContain('¥100.00')
    expect(dialog.text()).toContain('$120.00')
    expect(dialog.text()).toContain('$20.00')
    expect(dialog.text()).not.toContain('payment.admin.manualPayRecoveryNotice')

    // Close and open for EXPIRED subscription order
    const cancelBtn = dialog.findAll('button').find(btn => btn.text().includes('common.cancel'))
    await cancelBtn!.trigger('click')

    const expiredBtn = wrapper
      .find('[data-order-id="2"]')
      .findAll('button')
      .find(btn => btn.text().includes('payment.admin.manualPay'))
    await expiredBtn!.trigger('click')

    dialog = wrapper.find('[data-testid="base-dialog"][data-title="payment.admin.manualPayTitle"]')
    expect(dialog.exists()).toBe(true)
    expect(dialog.text()).toContain('sub-user')
    expect(dialog.text()).toContain('payment.admin.subscriptionOrder')
    expect(dialog.text()).toContain('payment.admin.manualPayRecoveryNotice')
    expect(dialog.text()).not.toContain('payment.orders.bonusAmount')
  })

  it('submits trimmed optional reason, guards double submission, and refreshes on success', async () => {
    let resolveRequest: ((val: unknown) => void) | null = null
    mockManualPayOrder.mockImplementation(
      () => new Promise(resolve => { resolveRequest = resolve }),
    )

    const wrapper = await mountView([makeOrder({ id: 55, status: 'PENDING' })])
    const manualBtn = wrapper
      .find('[data-order-id="55"]')
      .findAll('button')
      .find(btn => btn.text().includes('payment.admin.manualPay'))
    await manualBtn!.trigger('click')

    const dialog = wrapper.find('[data-testid="base-dialog"][data-title="payment.admin.manualPayTitle"]')
    await dialog.find('textarea').setValue('  bank transfer verified  ')

    await dialog.find('form').trigger('submit')
    await dialog.find('form').trigger('submit')

    expect(mockManualPayOrder).toHaveBeenCalledTimes(1)
    expect(mockManualPayOrder).toHaveBeenCalledWith(55, { reason: 'bank transfer verified' })

    const submitBtn = dialog.find('button[type="submit"]')
    expect(submitBtn.attributes('disabled')).toBeDefined()
    expect(submitBtn.text()).toContain('common.processing')

    resolveRequest!({ data: { message: 'manual payment completed' } })
    await flushPromises()

    expect(mockShowSuccess).toHaveBeenCalledWith('payment.admin.manualPaySuccess')
    expect(wrapper.find('[data-testid="base-dialog"][data-title="payment.admin.manualPayTitle"]').exists()).toBe(false)
    // Initial load + refresh after success
    expect(mockGetOrders).toHaveBeenCalledTimes(2)
  })

  it('omits payload when reason is empty and refreshes orders on error', async () => {
    mockManualPayOrder.mockRejectedValueOnce({
      status: 409,
      reason: 'CONFLICT',
      message: 'order status changed',
    })

    const wrapper = await mountView([makeOrder({ id: 88, status: 'FAILED' })])
    const manualBtn = wrapper
      .find('[data-order-id="88"]')
      .findAll('button')
      .find(btn => btn.text().includes('payment.admin.manualPay'))
    await manualBtn!.trigger('click')

    const dialog = wrapper.find('[data-testid="base-dialog"][data-title="payment.admin.manualPayTitle"]')
    await dialog.find('textarea').setValue('   ')
    await dialog.find('form').trigger('submit')
    await flushPromises()

    expect(mockManualPayOrder).toHaveBeenCalledWith(88, undefined)
    expect(mockShowError).toHaveBeenCalledWith('order status changed')
    // Initial load + refresh on error so partial transitions are reflected
    expect(mockGetOrders).toHaveBeenCalledTimes(2)
  })
})
