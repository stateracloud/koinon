// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from 'react'

// A small, safe Markdown renderer for agent replies: paragraphs, headings, lists, fenced code, **bold**, *italic*,
// `code` and http(s) links. It builds React elements only, never HTML, so a reply cannot inject markup. Anything it does
// not know stays as plain text.

type Block =
  | { kind: 'p'; text: string }
  | { kind: 'h'; level: number; text: string }
  | { kind: 'ul' | 'ol'; items: string[] }
  | { kind: 'code'; text: string }

function parseBlocks(src: string): Block[] {
  const lines = src.replace(/\r\n?/g, '\n').split('\n')
  const out: Block[] = []
  let para: string[] = []
  const flush = () => {
    if (para.length) out.push({ kind: 'p', text: para.join('\n') })
    para = []
  }
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    if (/^\s*```/.test(line)) {
      flush()
      const code: string[] = []
      for (i++; i < lines.length && !/^\s*```/.test(lines[i]); i++) code.push(lines[i])
      out.push({ kind: 'code', text: code.join('\n') })
      continue
    }
    const h = /^(#{1,6})\s+(.*)$/.exec(line)
    if (h) {
      flush()
      out.push({ kind: 'h', level: h[1].length, text: h[2] })
      continue
    }
    const li = /^\s*(?:([-*+])|(\d+)[.)])\s+(.*)$/.exec(line)
    if (li) {
      flush()
      const kind = li[1] ? 'ul' : 'ol'
      const last = out[out.length - 1]
      if (last && last.kind === kind) last.items.push(li[3])
      else out.push({ kind, items: [li[3]] })
      continue
    }
    if (line.trim() === '') flush()
    else para.push(line)
  }
  flush()
  return out
}

const inline = /(`[^`\n]+`)|(\*\*[^*\n]+\*\*)|(\*[^*\s][^*\n]*\*)|(\[[^\]\n]+\]\(https?:\/\/[^)\s]+\))/g

/** inlineNodes turns the inline marks of one text into elements. */
function inlineNodes(text: string): ReactNode[] {
  const nodes: ReactNode[] = []
  let at = 0
  for (const m of text.matchAll(inline)) {
    const i = m.index
    if (i > at) nodes.push(text.slice(at, i))
    const tok = m[0]
    const key = `${i}`
    if (m[1]) nodes.push(<code key={key} className="bg-muted rounded px-1 font-mono text-[0.9em]">{tok.slice(1, -1)}</code>)
    else if (m[2]) nodes.push(<strong key={key}>{inlineNodes(tok.slice(2, -2))}</strong>)
    else if (m[3]) nodes.push(<em key={key}>{inlineNodes(tok.slice(1, -1))}</em>)
    else {
      const [, label, href] = /^\[([^\]]+)\]\((.+)\)$/.exec(tok)!
      nodes.push(
        <a key={key} href={href} target="_blank" rel="noreferrer noopener" className="text-link underline">
          {label}
        </a>,
      )
    }
    at = i + tok.length
  }
  if (at < text.length) nodes.push(text.slice(at))
  return nodes
}

/** MarkdownText shows Markdown as text elements. */
export function MarkdownText({ text, className }: { text: string; className?: string }) {
  return (
    <div className={className ?? 'grid gap-2'} data-testid="markdown">
      {parseBlocks(text).map((b, i) => {
        switch (b.kind) {
          case 'p':
            return (
              <p key={i} className="whitespace-pre-wrap">
                {inlineNodes(b.text)}
              </p>
            )
          case 'h':
            return (
              <p key={i} role="heading" aria-level={Math.min(6, b.level + 2)} className="font-semibold">
                {inlineNodes(b.text)}
              </p>
            )
          case 'ul':
          case 'ol': {
            const Tag = b.kind
            return (
              <Tag key={i} className={b.kind === 'ul' ? 'list-disc pl-5' : 'list-decimal pl-5'}>
                {b.items.map((it, j) => (
                  <li key={j}>{inlineNodes(it)}</li>
                ))}
              </Tag>
            )
          }
          case 'code':
            return (
              <pre key={i} className="bg-muted overflow-x-auto rounded p-2 font-mono text-xs">
                {b.text}
              </pre>
            )
        }
      })}
    </div>
  )
}
