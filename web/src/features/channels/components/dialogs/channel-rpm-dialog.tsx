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
import { useQuery } from '@tanstack/react-query'
import { useTranslation } from 'react-i18next'

import { StaticDataTable } from '@/components/data-table'
import { Dialog } from '@/components/dialog'
import { ErrorState } from '@/components/error-state'
import { Skeleton } from '@/components/ui/skeleton'
import { toIntlLocale } from '@/i18n/languages'
import { formatNumber } from '@/lib/format'

import { getChannelMetrics } from '../../api'
import type { Channel } from '../../types'
import { useChannels } from '../channels-provider'

export function ChannelRPMDialog(props: {
  channel: Channel
  onClose: () => void
}) {
  const { t, i18n } = useTranslation()
  const { sensitiveVisible } = useChannels()
  const locale = toIntlLocale(i18n.resolvedLanguage || i18n.language)
  const query = useQuery({
    queryKey: ['channels', 'rpm', props.channel.id],
    queryFn: ({ signal }) =>
      getChannelMetrics([props.channel.id], 5, signal, true),
    refetchInterval: 15000,
    meta: { errorToast: false },
  })
  const status = query.data?.rpm?.find(
    (item) => item.channel_id === props.channel.id
  )
  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open) props.onClose()
      }}
      title={t('RPM limits')}
      description={sensitiveVisible ? props.channel.name : '••••'}
      contentClassName='sm:max-w-xl'
      bodyClassName='space-y-4'
    >
      <p className='text-muted-foreground text-xs'>
        {t('Usage in the last 60 seconds. Updates every 15 seconds.')}
      </p>
      {query.isPending && <Skeleton className='h-24 w-full' />}
      {(query.isError || query.data?.rpm_error) && (
        <ErrorState
          onRetry={() => {
            void query.refetch()
          }}
        />
      )}
      {!query.isPending && !query.isError && !query.data?.rpm_error && (
        <>
          <p>
            {t('Channel RPM limit')}:{' '}
            {status && status.limit > 0
              ? `${formatNumber(status.used, locale)} / ${formatNumber(status.limit, locale)}`
              : t('Unlimited')}
          </p>
          <p>
            {t('Rate-limit skips')}:{' '}
            {formatNumber(status?.skipped ?? 0, locale)}
          </p>
          <StaticDataTable
            data={[...(status?.models ?? [])].sort((a, b) =>
              a.model.localeCompare(b.model)
            )}
            getRowKey={(row) => row.model}
            columns={[
              {
                id: 'model',
                header: t('Upstream model'),
                cell: (row) => row.model,
              },
              {
                id: 'used',
                header: t('Used'),
                cell: (row) => formatNumber(row.used, locale),
              },
              {
                id: 'limit',
                header: t('Model RPM limit'),
                cell: (row) => formatNumber(row.limit, locale),
              },
            ]}
          />
        </>
      )}
    </Dialog>
  )
}
