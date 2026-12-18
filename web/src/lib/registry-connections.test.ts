// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import { splitList } from './registry-connections'

describe('splitList', () => {
  it('reads one entry for each line and keeps a comma in an entry', () => {
    expect(splitList(' /maven/a,b/ \n\n/npm/\r\n')).toEqual(['/maven/a,b/', '/npm/'])
  })
})
