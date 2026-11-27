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
import type { ComboboxInputOption } from '@/components/ui/combobox-input'

import { parseModelsString } from './model-mapping-validation'

// RPM buckets use the final mapped name. Resolve each mapping chain once,
// coalescing configured aliases while excluding mappings for unrelated models.
export function getChannelRPMModelOptions(
  configuredModels: string,
  modelMapping: string
): ComboboxInputOption[] {
  let mapping = new Map<string, string>()
  try {
    const parsed: unknown = JSON.parse(modelMapping || '{}')
    if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
      const entries = Object.entries(parsed)
      if (
        entries.every(
          (entry): entry is [string, string] => typeof entry[1] === 'string'
        )
      ) {
        mapping = new Map(entries)
      }
    }
  } catch {
    // The mapping editor validates partial/invalid JSON on submit. Keep the
    // configured names available while the user is still editing the mapping.
  }
  const resolved = new Map<string, string | null>()
  const aliases = new Map<string, string[]>()
  for (const model of new Set(parseModelsString(configuredModels))) {
    let target: string | null = model
    const path = new Set<string>()
    while (!resolved.has(target)) {
      if (path.has(target)) {
        target = null
        break
      }
      path.add(target)
      const next = mapping.get(target)
      if (!next || next === target) break
      target = next
    }
    if (target !== null && resolved.has(target)) {
      target = resolved.get(target) ?? null
    }
    for (const name of path) resolved.set(name, target)
    if (target === null) continue
    const names = aliases.get(target) ?? []
    if (model !== target) names.push(model)
    aliases.set(target, names)
  }
  return Array.from(aliases, ([value, names]) => ({
    value,
    label: names.length > 0 ? `${names.join(' / ')} → ${value}` : value,
  }))
}
