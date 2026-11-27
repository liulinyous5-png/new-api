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
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useForm } from 'react-hook-form'
import { afterEach, expect, test, vi } from 'vitest'

import { Form } from '@/components/ui/form'

import {
  CHANNEL_FORM_DEFAULT_VALUES,
  type ChannelFormValues,
} from '../../lib/channel-form'
import { ChannelRPMSettings } from '../drawers/channel-rpm-settings'

afterEach(cleanup)

function RPMForm(props: {
  disabled?: boolean
  initial?: Partial<ChannelFormValues>
  onSave?: (values: ChannelFormValues) => void
}) {
  const form = useForm<ChannelFormValues>({
    defaultValues: {
      ...CHANNEL_FORM_DEFAULT_VALUES,
      models: 'alias,alias2,plain',
      model_mapping: '{"alias":"upstream","alias2":"upstream"}',
      rpm_models: [{ model: '', limit: 10 }],
      ...props.initial,
    },
  })
  return (
    <Form {...form}>
      <form onSubmit={form.handleSubmit((values) => props.onSave?.(values))}>
        <ChannelRPMSettings disabled={props.disabled ?? false} />
        <button
          type='button'
          onClick={() => {
            form.setValue('models', 'new-model')
            form.setValue('model_mapping', '{"new-model":"new-upstream"}')
          }}
        >
          Change configured models
        </button>
        <button type='submit'>Save</button>
      </form>
    </Form>
  )
}

test('model RPM rows keep model, limit, and remove controls at the same fixed height', () => {
  render(
    <RPMForm
      initial={{
        rpm_models: [
          { model: 'upstream', limit: 20 },
          { model: '', limit: 0 },
        ],
      }}
    />
  )

  for (const model of screen.getAllByRole('combobox', {
    name: 'Upstream model',
  })) {
    const modelGroup = model.closest('[data-slot="input-group"]')
    expect(modelGroup).toHaveClass('h-full')
    expect(modelGroup?.parentElement).toHaveClass('h-8')
  }
  const controls = [
    ...screen.getAllByRole('spinbutton', { name: 'Model RPM limit' }),
    ...screen.getAllByRole('button', { name: 'Remove' }),
  ]
  for (const control of controls) {
    expect(control).toHaveClass('h-8')
  }
})

test('searching a configured alias selects and saves the upstream model', async () => {
  const user = userEvent.setup()
  const save = vi.fn()
  render(<RPMForm onSave={save} />)
  const model = screen.getByRole('combobox', { name: 'Upstream model' })
  await user.click(model)
  expect(screen.getAllByRole('option')).toHaveLength(2)
  await user.type(model, 'alias2')
  const option = await screen.findByRole('option', {
    name: 'alias / alias2 → upstream',
  })
  await user.click(option)
  expect(model).toHaveValue('alias / alias2 → upstream')
  expect(model).toHaveAttribute('aria-expanded', 'false')
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(save).toHaveBeenCalled())
  expect(save.mock.calls[0]?.[0].rpm_models).toEqual([
    { model: 'upstream', limit: 10 },
  ])
})

test('model changes update suggestions, preserve saved caps, and exclude choices selected by another row', async () => {
  const user = userEvent.setup()
  const save = vi.fn()
  render(
    <RPMForm
      initial={{
        rpm_models: [
          { model: 'upstream', limit: 20 },
          { model: '', limit: 10 },
        ],
      }}
      onSave={save}
    />
  )
  let inputs = screen.getAllByRole('combobox', { name: 'Upstream model' })
  await user.click(inputs[1])
  expect(screen.getByRole('option', { name: 'plain' })).toBeVisible()
  expect(
    screen.queryByRole('option', { name: 'alias / alias2 → upstream' })
  ).not.toBeInTheDocument()
  await user.keyboard('{Escape}')
  await user.click(
    screen.getByRole('button', { name: 'Change configured models' })
  )
  inputs = screen.getAllByRole('combobox', { name: 'Upstream model' })
  expect(inputs[0]).toHaveValue('upstream')
  await user.click(inputs[1])
  expect(
    screen.queryByRole('option', { name: 'plain' })
  ).not.toBeInTheDocument()
  await user.click(
    screen.getByRole('option', { name: 'new-model → new-upstream' })
  )
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(save).toHaveBeenCalled())
  expect(save.mock.calls[0]?.[0].rpm_models).toEqual([
    { model: 'upstream', limit: 20 },
    { model: 'new-upstream', limit: 10 },
  ])
})

test('keyboard selection works and disabled settings cannot open the dropdown', async () => {
  const user = userEvent.setup()
  const save = vi.fn()
  const view = render(<RPMForm onSave={save} />)
  const input = screen.getByRole('combobox', { name: 'Upstream model' })
  await user.click(input)
  await user.type(input, 'plain')
  await user.keyboard('{ArrowDown}{Enter}')
  await waitFor(() => expect(input).toHaveValue('plain'))
  await user.click(screen.getByRole('button', { name: 'Save' }))
  await waitFor(() => expect(save).toHaveBeenCalled())
  expect(save.mock.calls[0]?.[0].rpm_models[0].model).toBe('plain')
  view.rerender(<RPMForm disabled onSave={save} />)
  expect(input).toBeDisabled()
  await user.click(input)
  expect(input).toHaveAttribute('aria-expanded', 'false')
  expect(screen.queryByRole('listbox')).not.toBeInTheDocument()
})

test('an empty channel model list shows the shared empty state without changing the rule', async () => {
  const user = userEvent.setup()
  render(<RPMForm initial={{ models: '', model_mapping: '' }} />)
  const input = screen.getByRole('combobox', { name: 'Upstream model' })
  await user.click(input)
  expect(await screen.findByText('No results found')).toBeVisible()
  expect(screen.queryByRole('option')).not.toBeInTheDocument()
  await user.keyboard('{Escape}')
  expect(input).toHaveValue('')
})
