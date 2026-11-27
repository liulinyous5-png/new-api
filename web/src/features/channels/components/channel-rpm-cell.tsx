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
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import { isTagAggregateRow } from '../lib'
import type { Channel } from '../types'
import { useChannelMetrics } from './channel-metrics-context'

export function ChannelRPMCell(props: { channel: Channel }) {
  const { t, i18n } = useTranslation()
  const context = useChannelMetrics()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  if (isTagAggregateRow(props.channel)) return <span>—</span>
  if (context?.loading) return <Skeleton className='h-5 w-20' />
  if (context?.error || context?.data?.rpm_error) {
    return (
      <Button variant='ghost' size='sm' onClick={context?.refresh}>
        {t('Retry')}
      </Button>
    )
  }
  const status = context?.rpm.get(props.channel.id)
  if (!status) {
    return (
      <span className='text-muted-foreground text-xs'>{t('Unlimited')}</span>
    )
  }
  return (
    <Button
      variant='ghost'
      size='sm'
      className='h-auto px-0 py-1 text-xs tabular-nums'
      aria-label={t('View RPM limits')}
      onClick={() => context?.selectRPM(props.channel)}
    >
      {status.limit > 0
        ? `${formatNumber(status.used, locale)} / ${formatNumber(status.limit, locale)}`
        : t('Model RPM limits')}
    </Button>
  )
}
