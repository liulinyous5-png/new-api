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
import { useMemo } from 'react'
import { useFieldArray, useFormContext, useWatch } from 'react-hook-form'
import { useTranslation } from 'react-i18next'

import { Button } from '@/components/ui/button'
import { Combobox } from '@/components/ui/combobox'
import {
  FormControl,
  FormDescription,
  FormField,
  FormItem,
  FormLabel,
  FormMessage,
} from '@/components/ui/form'
import { Input } from '@/components/ui/input'

import type { ChannelFormValues } from '../../lib/channel-form'
import { getChannelRPMModelOptions } from '../../lib/channel-rpm'

export function ChannelRPMSettings(props: { disabled: boolean }) {
  const { t } = useTranslation()
  const form = useFormContext<ChannelFormValues>()
  const models = useFieldArray({ control: form.control, name: 'rpm_models' })
  const [configuredModels, modelMapping] = useWatch({
    control: form.control,
    name: ['models', 'model_mapping'],
  })
  const selectedModels = useWatch({
    control: form.control,
    name: 'rpm_models',
    compute: (limits) => limits?.map((limit) => limit.model) ?? [],
  })
  const configuredOptions = useMemo(
    () => getChannelRPMModelOptions(configuredModels, modelMapping ?? ''),
    [configuredModels, modelMapping]
  )
  const modelOptions = useMemo(() => {
    const selected = new Set(selectedModels.filter(Boolean))
    const available = configuredOptions.filter(
      (option) => !selected.has(option.value)
    )
    const byValue = new Map(
      configuredOptions.map((option) => [option.value, option])
    )
    const options = new Map([['', available]])
    for (const value of selected) {
      // Preserve saved limits when the model list/mapping changes. Editing
      // suggestions must never silently delete or rewrite an existing cap.
      const current = byValue.get(value) ?? { value, label: value }
      options.set(value, [current, ...available])
    }
    return options
  }, [configuredOptions, selectedModels])
  return (
    <fieldset
      disabled={props.disabled}
      className='space-y-4 rounded-lg border p-4 disabled:opacity-60'
    >
      <legend className='px-1 text-sm font-medium'>{t('RPM limits')}</legend>
      <p className='text-muted-foreground text-xs'>
        {t(
          'Limits apply to a rolling 60-second window. Zero means unlimited. Model aliases share the mapped upstream model limit.'
        )}
      </p>
      <FormField
        control={form.control}
        name='rpm_total'
        render={({ field }) => (
          <FormItem>
            <FormLabel>{t('Channel RPM limit')}</FormLabel>
            <FormControl>
              <Input
                type='number'
                min={0}
                max={100000}
                step={1}
                {...field}
                value={field.value ?? 0}
                onChange={(event) => field.onChange(Number(event.target.value))}
              />
            </FormControl>
            <FormDescription>
              {t('Shared by all models and keys in this channel.')}
            </FormDescription>
            <FormMessage />
          </FormItem>
        )}
      />
      <FormField
        control={form.control}
        name='rpm_models'
        render={() => (
          <FormItem>
            <FormLabel>{t('Model RPM limits')}</FormLabel>
            <div className='space-y-3'>
              {models.fields.map((row, index) => (
                <div
                  key={row.id}
                  className='grid items-start gap-2 sm:grid-cols-[minmax(0,1fr)_8rem_auto]'
                >
                  <FormField
                    control={form.control}
                    name={`rpm_models.${index}.model`}
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel className='sr-only'>
                          {t('Upstream model')}
                        </FormLabel>
                        <FormControl>
                          <Combobox
                            className='h-8'
                            options={modelOptions.get(field.value ?? '') ?? []}
                            value={field.value}
                            onValueChange={(value) =>
                              field.onChange(value ?? '')
                            }
                            onBlur={field.onBlur}
                            name={field.name}
                            ref={field.ref}
                            disabled={props.disabled}
                            placeholder={t('Upstream model')}
                          />
                        </FormControl>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                  <FormField
                    control={form.control}
                    name={`rpm_models.${index}.limit`}
                    render={({ field }) => (
                      <FormItem>
                        <FormLabel className='sr-only'>
                          {t('Model RPM limit')}
                        </FormLabel>
                        <FormControl>
                          <Input
                            type='number'
                            min={0}
                            max={100000}
                            step={1}
                            {...field}
                            onChange={(event) =>
                              field.onChange(Number(event.target.value))
                            }
                          />
                        </FormControl>
                        <FormMessage />
                      </FormItem>
                    )}
                  />
                  <Button
                    type='button'
                    variant='ghost'
                    onClick={() => models.remove(index)}
                  >
                    {t('Remove')}
                  </Button>
                </div>
              ))}
            </div>
            <Button
              type='button'
              variant='outline'
              disabled={models.fields.length >= 100}
              onClick={() => models.append({ model: '', limit: 0 })}
            >
              {t('Add model limit')}
            </Button>
            <FormMessage />
          </FormItem>
        )}
      />
    </fieldset>
  )
}
