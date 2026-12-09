// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { SetupGuideSteps } from '@/components/setup-guide'
import { CheckResultSchema } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import type { GuideStep } from '@/lib/connector'

const steps: GuideStep[] = [
  { id: 'app', title: 'Create the app', body: 'Do it.', links: [], values: [], fields: [] },
  { id: 'key', title: 'Add the key', body: 'Paste it.', links: [], values: [], fields: [] },
]
const result = (check: string, step: string, ok: boolean) => create(CheckResultSchema, { check, step, ok, message: ok ? '' : 'broke' })

describe('SetupGuideSteps collapse (#1594)', () => {
  it('folds the steps into "All 2 checks passed" while every check passed', () => {
    render(<SetupGuideSteps steps={steps} results={[result('a', 'app', true), result('b', 'key', true)]} collapseWhenPassed />)
    expect(screen.getByText('All 2 checks passed')).toBeInTheDocument()
    expect(screen.getByText('All 2 checks passed').closest('details')).not.toHaveAttribute('open')
  })

  it('keeps the steps open when a check failed or nothing ran', () => {
    const { unmount } = render(<SetupGuideSteps steps={steps} results={[result('a', 'app', true), result('b', 'key', false)]} collapseWhenPassed />)
    expect(screen.queryByText(/checks passed/)).not.toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'Setup steps' })).toBeInTheDocument()
    unmount()
    render(<SetupGuideSteps steps={steps} collapseWhenPassed />)
    expect(screen.queryByText(/checks passed/)).not.toBeInTheDocument()
  })
})

describe('SetupGuideSteps warnings (#1787)', () => {
  const warning = create(CheckResultSchema, { check: 'gateway', ok: true, warning: true, message: 'Koinon could not test the host through koinon-gateway.' })

  it('folds the steps but says that a passed check has a warning', () => {
    render(<SetupGuideSteps steps={steps} results={[result('a', 'app', true), warning]} collapseWhenPassed />)
    expect(screen.getByText('All 2 checks passed, one with a warning')).toBeInTheDocument()
  })

  it('shows a warning at its step as a warning, not as a pass', () => {
    render(<SetupGuideSteps steps={steps} results={[create(CheckResultSchema, { check: 'w', step: 'key', ok: true, warning: true, message: 'look at this' })]} />)
    const item = screen.getByRole('list', { name: 'Checks for Add the key' }).querySelector('li')
    expect(item).toHaveTextContent('Warning: look at this (w)')
    expect(item).toHaveAttribute('data-warning', 'true')
  })
})
