// SPDX-License-Identifier: Apache-2.0

import { LoginScheme, RegistryFormat, type RegistryConnection } from '@/gen/koinon/registry/v1alpha1/registry_pb'

/** registryFormats are the package formats an admin can choose, in the order of the form. */
export const registryFormats = [
  { value: RegistryFormat.MAVEN, label: 'Maven' },
  { value: RegistryFormat.NPM, label: 'npm' },
  { value: RegistryFormat.PYPI, label: 'PyPI' },
  { value: RegistryFormat.GO, label: 'Go modules' },
  { value: RegistryFormat.CARGO, label: 'Cargo' },
  { value: RegistryFormat.NUGET, label: 'NuGet' },
  { value: RegistryFormat.RUBYGEMS, label: 'RubyGems' },
  { value: RegistryFormat.COMPOSER, label: 'Composer' },
  { value: RegistryFormat.OCI, label: 'OCI images' },
  { value: RegistryFormat.HELM, label: 'Helm' },
  { value: RegistryFormat.GENERIC, label: 'Generic files' },
] as const

export function formatLabel(f: RegistryFormat): string {
  return registryFormats.find((x) => x.value === f)?.label ?? 'Unknown'
}

/** hostPort is the address of a connection: the host, and the port when it is not 443. */
export function hostPort(c: Pick<RegistryConnection, 'host' | 'port'>): string {
  return c.port && c.port !== 443 ? `${c.host}:${c.port}` : c.host
}

/** splitList reads a list that an admin types: one entry for each line, with no empty entries. A path can hold a comma. */
export function splitList(s: string): string[] {
  return s
    .split('\n')
    .map((x) => x.trim())
    .filter(Boolean)
}

export type RegistryForm = {
  name: string
  host: string
  port: string
  pathPrefixes: string
  formats: RegistryFormat[]
  downloadHosts: string
  goHosts: string
  placeholders: string
  scheme: LoginScheme
  user: string
  secret: string
}

export function initialRegistryForm(c?: RegistryConnection): RegistryForm {
  return {
    name: c?.name ?? '',
    host: c?.host ?? '',
    port: c && c.port !== 443 ? String(c.port) : '',
    pathPrefixes: c?.pathPrefixes.join('\n') ?? '',
    formats: c ? [...c.formats] : [],
    downloadHosts: c?.downloadHosts.join('\n') ?? '',
    goHosts: c?.goHosts.join('\n') ?? '',
    placeholders: c?.placeholders.join('\n') ?? '',
    scheme: c?.loginScheme ?? LoginScheme.BASIC,
    user: c?.loginUser ?? '',
    secret: '',
  }
}

/**
 * keepsLogin is true when an update can keep the stored login: the host, the port, the scheme and the user name are
 * the same. Any other change needs a new password or token, because the stored one belongs to the old registry and
 * login. A login that is lost with a lost gateway key is not kept either. The server checks the same rule.
 */
export function keepsLogin(f: RegistryForm, c?: RegistryConnection): boolean {
  if (!c || c.loginLostAt) return false
  const port = f.port.trim() === '' ? 443 : Number(f.port.trim())
  return (
    f.host.trim().toLowerCase() === c.host &&
    port === (c.port || 443) &&
    f.scheme === c.loginScheme &&
    (f.scheme !== LoginScheme.BASIC || f.user.trim() === c.loginUser)
  )
}

const hostRe = /^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$/

/** registryFormErrors checks what the page can check. The server checks all of it again. */
export function registryFormErrors(f: RegistryForm, c?: RegistryConnection) {
  const host = f.host.trim().toLowerCase()
  const port = f.port.trim()
  const keep = keepsLogin(f, c)
  return {
    name: f.name.trim() ? undefined : 'Enter a name.',
    host:
      hostRe.test(host) && host !== 'localhost' && !host.endsWith('.localhost')
        ? undefined
        : 'Enter a DNS name, for example artifactory.example.com, with no scheme, port or path. Do not enter localhost.',
    port: port === '' || (/^\d+$/.test(port) && Number(port) >= 1 && Number(port) <= 65535) ? undefined : 'Enter a port from 1 to 65535, or leave it empty for 443.',
    pathPrefixes: splitList(f.pathPrefixes).every((p) => p.startsWith('/')) ? undefined : 'Each path starts with "/".',
    formats: f.formats.length > 0 ? undefined : 'Choose at least one format.',
    user: f.scheme !== LoginScheme.BASIC || f.user.trim() ? undefined : 'Enter the user name of the login.',
    secret: f.secret === '' && keep ? undefined : f.secret.length >= 8 && !/\s/.test(f.secret) ? undefined : 'Enter the password or token: at least 8 characters, with no spaces.',
  }
}

/** needsPlatformAdmin is true for a port other than 443, which only a platform admin can save. */
export function needsPlatformAdmin(f: RegistryForm): boolean {
  const p = f.port.trim()
  return p !== '' && p !== '443'
}
