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
import { expect, test } from 'vitest'

import { getChannelRPMModelOptions } from '../channel-rpm'

test('configured aliases resolve to one final upstream RPM bucket', () => {
  expect(
    getChannelRPMModelOptions(
      ' alias, alias2, plain, alias,Target ',
      JSON.stringify({
        alias: 'middle',
        middle: 'Target',
        alias2: 'Target',
        unconfigured: 'unrelated',
      })
    )
  ).toEqual([
    { value: 'Target', label: 'alias / alias2 → Target' },
    { value: 'plain', label: 'plain' },
  ])
})

test('case-sensitive models and self mappings remain selectable while cycles are excluded', () => {
  expect(
    getChannelRPMModelOptions(
      'A,a,self,cycle,alias',
      JSON.stringify({
        self: 'self',
        cycle: 'loop',
        loop: 'cycle',
        alias: 'cycle',
      })
    )
  ).toEqual([
    { value: 'A', label: 'A' },
    { value: 'a', label: 'a' },
    { value: 'self', label: 'self' },
  ])
})

test.each(['{', '[]', 'null', '{"a":1}'])(
  'partial or invalid mapping %s does not break configured model choices',
  (mapping) => {
    expect(getChannelRPMModelOptions(' a, b, a ', mapping)).toEqual([
      { value: 'a', label: 'a' },
      { value: 'b', label: 'b' },
    ])
  }
)

test('empty lists and object property names do not create phantom model choices', () => {
  expect(getChannelRPMModelOptions('', '{"a":"b"}')).toEqual([])
  expect(getChannelRPMModelOptions('constructor,__proto__', '{}')).toEqual([
    { value: 'constructor', label: 'constructor' },
    { value: '__proto__', label: '__proto__' },
  ])
})
