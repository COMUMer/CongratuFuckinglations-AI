/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { act, renderHook } from '@testing-library/react'
import { toast } from 'sonner'
import { afterEach, describe, expect, it, vi } from 'vitest'

import { api } from '@/lib/api'

import { PAYMENT_TYPES } from '../../constants'
import { usePayment } from '../use-payment'

afterEach(() => vi.restoreAllMocks())

describe('USDT payment processing', () => {
  it.each([PAYMENT_TYPES.USDT_TRC20, PAYMENT_TYPES.USDT_ERC20])(
    'requests %s and opens the gateway checkout page',
    async (paymentType) => {
      const request = vi.spyOn(api, 'post').mockResolvedValue({
        data: {
          success: true,
          message: 'success',
          data: {
            payment_url: 'https://pay.example.com/pay/checkout-counter/trade-1',
            order_id: 'USDT1001',
            actual_amount: 9.86,
          },
        },
      })
      const successToast = vi
        .spyOn(toast, 'success')
        .mockImplementation(() => '')
      const open = vi.spyOn(window, 'open').mockImplementation(() => null)

      const { result } = renderHook(() => usePayment())
      let succeeded = false
      await act(async () => {
        succeeded = await result.current.processPayment(10, paymentType)
      })

      expect(succeeded).toBe(true)
      expect(request).toHaveBeenCalledWith(
        '/api/user/usdt/pay',
        { amount: 10, payment_method: paymentType },
        { skipBusinessError: true }
      )
      expect(open).toHaveBeenCalledWith(
        'https://pay.example.com/pay/checkout-counter/trade-1',
        '_blank'
      )
      expect(successToast).toHaveBeenCalledTimes(1)
      expect(result.current.processing).toBe(false)
    }
  )
})
