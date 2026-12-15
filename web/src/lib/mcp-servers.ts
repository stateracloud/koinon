// SPDX-License-Identifier: Apache-2.0

import { Health, Tier, type Allowance, type Server, type Tool } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'

/** A server name is a DNS label of at most 24 characters: it is part of the gateway target name. */
export const maxServerNameLength = 24
const namePattern = /^[a-z0-9]([a-z0-9-]*[a-z0-9])?$/

export function serverNameError(name: string): string | undefined {
  if (name.length === 0 || name.length > maxServerNameLength || !namePattern.test(name)) {
    return `Name must be 1 to ${maxServerNameLength} lowercase letters, digits and dashes, starting and ending with a letter or digit, such as docs.`
  }
  return undefined
}

export function serverUrlError(url: string): string | undefined {
  return /^https?:\/\/\S+$/.test(url.trim()) ? undefined : 'URL must start with http:// or https://.'
}

export const transports = [
  { value: 'streamable-http', label: 'Streamable HTTP' },
  { value: 'sse', label: 'Server-sent events (SSE)' },
] as const

export function transportLabel(t: string): string {
  return transports.find((x) => x.value === t)?.label ?? t
}

/** The kinds a server can declare (ADR 0084): what the leak guard treats as its role. */
export const serverKinds = [
  {
    value: 'fetch',
    label: 'Fetch',
    help: 'Reads web pages or other documents an outsider can write.',
  },
  {
    value: 'search',
    label: 'Search',
    help: 'Sends a query out and returns results.',
  },
  { value: 'other', label: 'Other', help: 'Anything else.' },
] as const

/**
 * The session legs a server's results can set, in the canonical order the API answers them. Where a
 * call goes is not a server leg: it is the sink class of each tool (ADR 0091), see sinkClasses.
 */
export const dataLegs = [
  {
    value: 'untrusted_input',
    label: 'Returns untrusted input',
    help: 'Its results can contain text an outsider wrote.',
  },
  {
    value: 'private_data',
    label: 'Reads private data',
    help: 'It can read data that belongs to the org or its users.',
  },
] as const

export function kindLabel(k: string): string {
  return serverKinds.find((x) => x.value === k)?.label ?? k
}

export function legsText(legs: readonly string[]): string {
  if (legs.length === 0) return 'none'
  return dataLegs
    .filter((l) => legs.includes(l.value))
    .map((l) => l.label.toLowerCase())
    .join(', ')
}

/** The class of a server nobody classified: kind other, both legs (the cautious default). */
export const defaultKind = 'other'
export const defaultLegs: readonly string[] = dataLegs.map((l) => l.value)

/** toggleLeg adds or drops a leg, keeping the canonical order. */
export function toggleLeg(legs: readonly string[], leg: string, on: boolean): string[] {
  return dataLegs.map((l) => l.value).filter((v) => (v === leg ? on : legs.includes(v)))
}

/** The sink classes of a tool call (ADR 0091 decision 1), from the least to the most exposed. */
export const sinkClasses = [
  { value: 'none', label: 'None', help: 'Reads only; nothing leaves.' },
  { value: 'internal', label: 'Internal', help: 'Writes only into a system the org owns and does not publish.' },
  { value: 'external-low', label: 'External, small', help: 'A small payload in an address or query to an outside party: a fetch, a search.' },
  { value: 'external-high', label: 'External, free text', help: 'Free text to a party outside the org: a public issue, an email, a chat post. The default.' },
] as const

/** How a tool's class is decided (ADR 0091 decision 3). */
export const sinkDerivations = [
  { value: 'fixed', label: 'Fixed class', args: 0, hint: '' },
  {
    value: 'code_host',
    label: 'From the repository',
    args: 2,
    hint: 'The owner and the repository arguments, in that order, for example owner, repo. Internal only for a repository in the org’s code-host scope that is not public.',
  },
  {
    value: 'fetch',
    label: 'From the URL',
    args: 1,
    hint: 'The URL argument, for example url. Internal for a fetch-trusted host, otherwise a small external payload.',
  },
] as const

export const defaultSinkClass = 'external-high'

export function sinkClassLabel(c: string): string {
  return sinkClasses.find((x) => x.value === c)?.label ?? c
}

type SinkLike = {
  sinkClass: string
  derivation: string
  addressArgs: readonly string[]
  resultUntrustedInput?: boolean
  resultPrivateData?: boolean
}

/** isDefaultSink reports a tool nobody declared: external-high, fixed, nothing else. */
export function isDefaultSink(s?: SinkLike): boolean {
  return !s || (s.sinkClass === defaultSinkClass && s.derivation === 'fixed' && s.addressArgs.length === 0 && s.resultUntrustedInput === undefined && s.resultPrivateData === undefined)
}

/** sinkText says in one line where a tool's calls go. */
export function sinkText(s?: SinkLike): string {
  if (isDefaultSink(s)) return `${sinkClassLabel(defaultSinkClass)} (not declared)`
  const x = s as SinkLike
  const addr = x.addressArgs.length > 0 ? `; address: ${x.addressArgs.join(', ')}` : ''
  if (x.derivation === 'code_host') return `from the repository${addr}`
  if (x.derivation === 'fetch') return `from the URL${addr}`
  return `${sinkClassLabel(x.sinkClass)}${addr}`
}

/** The three answers for what a tool's results carry: the server's own leg, or yes, or no. */
export type ResultLeg = 'server' | 'yes' | 'no'

export type SinkFormState = {
  sinkClass: string
  derivation: string
  /** The address arguments as typed, comma separated. */
  addressArgs: string
  resultUntrustedInput: ResultLeg
  resultPrivateData: ResultLeg
}

const toResultLeg = (v?: boolean): ResultLeg => (v === undefined ? 'server' : v ? 'yes' : 'no')
const fromResultLeg = (v: ResultLeg): boolean | undefined => (v === 'server' ? undefined : v === 'yes')

export function sinkFormOf(s?: SinkLike): SinkFormState {
  return {
    sinkClass: s?.sinkClass || defaultSinkClass,
    derivation: s?.derivation || 'fixed',
    addressArgs: (s?.addressArgs ?? []).join(', '),
    resultUntrustedInput: toResultLeg(s?.resultUntrustedInput),
    resultPrivateData: toResultLeg(s?.resultPrivateData),
  }
}

export function parseArgs(text: string): string[] {
  return text
    .split(',')
    .map((a) => a.trim())
    .filter((a) => a !== '')
}

const argName = /^[A-Za-z_][A-Za-z0-9_.-]{0,63}$/

/** validateSink returns what is wrong with the form, or undefined. The API checks the same again. */
export function validateSink(f: SinkFormState): string | undefined {
  const args = parseArgs(f.addressArgs)
  const d = sinkDerivations.find((x) => x.value === f.derivation)
  if (!d) return 'Choose how the class is decided.'
  if (d.args > 0 && args.length !== d.args) return `${d.label} names ${d.args === 1 ? 'one argument' : 'two arguments'}.`
  if (args.length > 8) return 'Name at most 8 address arguments.'
  const bad = args.find((a) => !argName.test(a))
  if (bad) return `"${bad}" is not an argument name.`
  if (new Set(args).size !== args.length) return 'An argument is listed twice.'
  return undefined
}

/** buildSink turns the form into the request. A derived tool's class is external-high, its fallback. */
export function buildSink(f: SinkFormState) {
  return {
    sinkClass: f.derivation === 'fixed' ? f.sinkClass : defaultSinkClass,
    derivation: f.derivation,
    addressArgs: parseArgs(f.addressArgs),
    resultUntrustedInput: fromResultLeg(f.resultUntrustedInput),
    resultPrivateData: fromResultLeg(f.resultPrivateData),
  }
}

export type CredentialMode = 'none' | 'bearer' | 'custom'

export const bearerHeader = 'Authorization'
export const bearerPrefix = 'Bearer '

export type ServerFormState = {
  name: string
  url: string
  transport: string
  mode: CredentialMode
  /** The header name, for the custom mode. */
  header: string
  /** The secret; write-only, never prefilled. */
  value: string
  /** Edit only: drop the stored credential. */
  removeCredential: boolean
  /** Create only: what the server exposes. An edit leaves the class to its own control. */
  kind: string
  legs: string[]
  /** PEM certificates of the one CA that signs the server's certificate; only this CA is trusted for the server. Empty for the public roots. */
  caBundle: string
  /** Do not verify the server's certificate (like curl -k). https only; never with a CA certificate. */
  insecureSkipVerify: boolean
  /** Show the server's tools that no admin reviewed to agents before the review (ADR 0125). Off by default. */
  showUnreviewedTools: boolean
}

/** initialMode is the credential mode a stored credential's header and prefix correspond to. */
/** hadCredential: a credential is stored, or was and was lost with a key (its header and prefix stay). */
function hadCredential(s?: Server): s is Server {
  return !!s && (s.hasCredential || !!s.credentialLostAt)
}

export function initialMode(s?: Server): CredentialMode {
  if (!hadCredential(s)) return 'none'
  return s.credentialHeader.toLowerCase() === bearerHeader.toLowerCase() && s.credentialPrefix === bearerPrefix ? 'bearer' : 'custom'
}

export function initialForm(s?: Server): ServerFormState {
  return {
    name: s?.name ?? '',
    url: s?.url ?? '',
    transport: s?.transport || 'streamable-http',
    mode: initialMode(s),
    header: hadCredential(s) && initialMode(s) === 'custom' ? s.credentialHeader : '',
    value: '',
    removeCredential: false,
    kind: s?.kind || defaultKind,
    legs: s ? [...s.dataClass] : [...defaultLegs],
    caBundle: s?.caBundle ?? '',
    insecureSkipVerify: s?.insecureSkipVerify ?? false,
    showUnreviewedTools: s?.showUnreviewedTools ?? false,
  }
}

/** The CA bundle holds certificates only, on an https URL. The API checks it again; this saves a round trip. */
export function caBundleError(f: ServerFormState): string | undefined {
  const bundle = f.caBundle.trim()
  if (bundle === '') return undefined
  if (!/^https:\/\//i.test(f.url.trim())) return 'A CA certificate needs an https URL.'
  if (new TextEncoder().encode(bundle).length > 64 << 10) return 'The CA certificates are larger than 64 KiB.'
  if (/-----BEGIN (?!CERTIFICATE-----)[A-Z ]*-----/.test(bundle) || !/-----BEGIN CERTIFICATE-----/.test(bundle)) {
    return 'Paste PEM certificates only: each starts with -----BEGIN CERTIFICATE-----. Never paste a private key.'
  }
  return undefined
}

/** Skipping verification needs an https URL and excludes a CA certificate. The API checks it again. */
export function insecureError(f: ServerFormState): string | undefined {
  if (!f.insecureSkipVerify) return undefined
  if (f.caBundle.trim() !== '') return 'Choose a CA certificate or skip verification, not both.'
  if (!/^https:\/\//i.test(f.url.trim())) return 'Skipping verification needs an https URL.'
  return undefined
}

export function headerError(f: ServerFormState): string | undefined {
  if (f.mode !== 'custom') return undefined
  return /^[A-Za-z0-9!#$%&'*+.^_`|~-]+$/.test(f.header.trim()) ? undefined : 'Header name must be a valid HTTP header name such as X-Api-Key.'
}

export function valueError(f: ServerFormState, stored: boolean): string | undefined {
  if (f.mode === 'none' || f.removeCredential) return undefined
  // An edit may keep the stored secret; anything else needs one.
  return f.value === '' && !stored ? 'Type the secret value, or choose No credential.' : undefined
}

export function formErrors(f: ServerFormState, server?: Server) {
  return {
    name: server ? undefined : serverNameError(f.name),
    url: serverUrlError(f.url),
    header: headerError(f),
    value: valueError(f, !!server?.hasCredential && initialMode(server) === f.mode),
    caBundle: caBundleError(f),
    insecureSkipVerify: insecureError(f),
  }
}

export type CreateServerInput = {
  name: string
  url: string
  transport: string
  credentialHeader: string
  credentialPrefix: string
  credentialValue: string
  caBundle: string
  insecureSkipVerify: boolean
  showUnreviewedTools: boolean
  class: { kind: string; dataClass: string[] }
}

function credentialParts(f: ServerFormState): { header: string; prefix: string } {
  return f.mode === 'bearer' ? { header: bearerHeader, prefix: bearerPrefix } : { header: f.header.trim(), prefix: '' }
}

/** buildCreateRequest turns the form into the CreateServer fields; no credential leaves them all empty. */
export function buildCreateRequest(f: ServerFormState): CreateServerInput {
  const withSecret = f.mode !== 'none' && f.value !== ''
  const c = credentialParts(f)
  return {
    name: f.name,
    url: f.url.trim(),
    transport: f.transport,
    credentialHeader: withSecret ? c.header : '',
    credentialPrefix: withSecret ? c.prefix : '',
    credentialValue: withSecret ? f.value : '',
    caBundle: f.caBundle.trim(),
    insecureSkipVerify: f.insecureSkipVerify,
    showUnreviewedTools: f.showUnreviewedTools,
    class: { kind: f.kind, dataClass: [...f.legs] },
  }
}

export type UpdateServerInput = {
  url?: string
  transport?: string
  credentialHeader?: string
  credentialPrefix?: string
  credentialValue?: string
  removeCredential?: boolean
  /** The new CA bundle; an empty string goes back to the public roots. */
  caBundle?: string
  /** Turn the certificate check off (true) or back on (false). */
  insecureSkipVerify?: boolean
  /** Show tools that no admin reviewed before the review (true) or hide them until the review (false). */
  showUnreviewedTools?: boolean
}

/** buildUpdateRequest sends only what changed; a stored secret stays unless a new one is typed or removal is asked for. */
export function buildUpdateRequest(s: Server, f: ServerFormState): UpdateServerInput {
  const out: UpdateServerInput = {}
  if (f.url.trim() !== s.url) out.url = f.url.trim()
  if (f.transport !== s.transport) out.transport = f.transport
  if (f.caBundle.trim() !== s.caBundle.trim()) out.caBundle = f.caBundle.trim()
  if (f.insecureSkipVerify !== s.insecureSkipVerify) out.insecureSkipVerify = f.insecureSkipVerify
  if (f.showUnreviewedTools !== s.showUnreviewedTools) out.showUnreviewedTools = f.showUnreviewedTools
  if (f.removeCredential || f.mode === 'none') {
    if (hadCredential(s)) out.removeCredential = true
    return out
  }
  const c = credentialParts(f)
  if (f.value !== '') {
    out.credentialHeader = c.header
    out.credentialPrefix = c.prefix
    out.credentialValue = f.value
  } else if (s.hasCredential && (c.header.toLowerCase() !== s.credentialHeader.toLowerCase() || c.prefix !== s.credentialPrefix)) {
    out.credentialHeader = c.header
    out.credentialPrefix = c.prefix
  }
  return out
}

/** serverErrorField says which form field a server's refusal is about, so the message sits next to it. */
export function serverErrorField(message: string): 'name' | 'url' | 'credential' | 'ca' | undefined {
  if (/\bca\b|caBundle|certificate|insecureSkipVerify/i.test(message)) return 'ca'
  if (/oauth|\burls?\b|address|loopback|private|scheme|https?:|\bhost\b|resolve/i.test(message)) return 'url'
  if (/\bname\b/i.test(message)) return 'name'
  if (/credential|header|secret|token/i.test(message)) return 'credential'
  return undefined
}

export function serverEditable(s: Server): boolean {
  return s.source !== 'secret'
}

/** True when the server can be deleted here: entered here, or declared with its Secret gone. */
export function serverDeletable(s: Server): boolean {
  return s.source !== 'secret' || s.removed
}

export function sourceLabel(s: Server): string {
  return s.source === 'secret' ? `Managed by Secret ${s.managedBySecret}` : 'UI'
}

export const tiers = [
  { value: Tier.ASK, label: 'Ask', help: 'A human approves each call.' },
  { value: Tier.AUTO, label: 'Allow', help: 'The agent calls the tool directly.' },
  { value: Tier.NEVER, label: 'Deny', help: 'No agent may call the tool.' },
] as const

export function tierLabel(t: Tier): string {
  return tiers.find((x) => x.value === t)?.label ?? 'Ask'
}

export const tierExplanation = 'Ask means a human approves each call; Allow means the agent calls the tool directly.'

export function healthLabel(h: Health): string {
  switch (h) {
    case Health.HEALTHY:
      return 'Healthy'
    case Health.UNHEALTHY:
      return 'Unhealthy'
    default:
      return 'Unknown'
  }
}

export function toolsOf(tools: readonly Tool[], serverId: string): Tool[] {
  return tools.filter((t) => t.serverId === serverId)
}

/** True when the tool is read-only by the server's own say-so but not yet Auto: a suggestion only. */
export function suggestsAuto(t: Tool): boolean {
  return t.present && t.readOnlyHint && t.tier !== Tier.AUTO
}

/**
 * waitsForReview is true for a listed tool whose current text no admin approved: a new tool, or a tool
 * whose text changed since the last review. The gateway does not serve that text until an admin
 * reviews it (ADR 0125, #1132).
 */
export function waitsForReview(t: Tool): boolean {
  return t.present && (t.reviewReason !== '' || (t.toolHash !== '' && t.toolHash !== t.approvedHash))
}

/**
 * absentUnreviewed is true for a tool that the server no longer lists and that no admin ever reviewed
 * (no approved text, no tier an admin set). Reviewing the server's tools deletes such rows (#1216).
 */
export function absentUnreviewed(t: Tool): boolean {
  return !t.present && t.approvedHash === '' && t.tierSetBy === ''
}

export type ToolSummary = { total: number; review: number; suggested: number; gone: number }

/** summarizeTools counts what needs the admin's eyes: reviews and read-only suggestions. */
export function summarizeTools(tools: readonly Tool[]): ToolSummary {
  return {
    total: tools.filter((t) => t.present).length,
    review: tools.filter(waitsForReview).length,
    suggested: tools.filter(suggestsAuto).length,
    gone: tools.filter((t) => !t.present).length,
  }
}

export function summaryText(s: ToolSummary): string {
  const parts = [`${s.total} ${s.total === 1 ? 'tool' : 'tools'}`]
  if (s.review) parts.push(`${s.review} ${s.review === 1 ? 'waits' : 'wait'} for review`)
  if (s.suggested) parts.push(`${s.suggested} suggested read-only`)
  return parts.join(', ')
}

/**
 * waitingNotice is the short "tools waiting" text of a server in the list (ADR 0125 decision 10): what
 * "Review all" on its page would act on. Empty when nothing waits.
 */
export function waitingNotice(server: Server, tools: readonly Tool[]): string {
  const review = tools.filter(waitsForReview).length
  const capped = server.unreviewedToolsCappedAt ? 'at the limit of unreviewed tools' : ''
  if (review) return `${review} ${review === 1 ? 'tool waits' : 'tools wait'} for review${capped && `, ${capped}`}`
  if (capped) return 'At the limit of unreviewed tools'
  if (tools.some(absentUnreviewed)) return 'Tools to remove'
  return ''
}

/** AllowState is one server's checkbox state in the agent's allowlist editor. */
export type AllowState = { allowed: boolean; limited: boolean; tools: readonly string[] }

export function allowStateFrom(allowances: readonly Allowance[]): Record<string, AllowState> {
  const out: Record<string, AllowState> = {}
  for (const a of allowances) out[a.serverId] = { allowed: true, limited: a.tools.length > 0, tools: [...a.tools] }
  return out
}

/** allowlistProblem names a server whose limit is on but picks no tools (that would allow the whole server). */
export function allowlistProblem(servers: readonly Server[], state: Record<string, AllowState>): string | undefined {
  for (const s of servers) {
    const st = state[s.id]
    if (st?.allowed && st.limited && st.tools.length === 0) return `Pick at least one tool of ${s.name}, or turn off the limit to allow the whole server.`
  }
  return undefined
}

/** buildAllowlist is the SetAgentServers list: allowed servers only; an empty tools list means the whole server. */
export function buildAllowlist(servers: readonly Server[], state: Record<string, AllowState>): { serverId: string; tools: string[] }[] {
  return servers.flatMap((s) => {
    const st = state[s.id]
    if (!st?.allowed) return []
    return [{ serverId: s.id, tools: st.limited ? [...st.tools].sort() : [] }]
  })
}

/** entryFits says whether a sink catalog entry can be linked to a server at url: an entry with required URLs applies only at one of them (#1930). */
export function entryFits(e: { requiredUrls: string[] }, url: string): boolean {
  return e.requiredUrls.length === 0 || e.requiredUrls.includes(url)
}
