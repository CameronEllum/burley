/** Path helpers for resolving vault-relative references. */

/** Directory part of a vault-relative file path ("" for root). */
export function dirOf(filePath: string): string {
  const i = filePath.lastIndexOf('/')
  return i === -1 ? '' : filePath.slice(0, i)
}

/** File name part of a vault-relative path. */
export function baseName(filePath: string): string {
  const i = filePath.lastIndexOf('/')
  return i === -1 ? filePath : filePath.slice(i + 1)
}

/** Strip a Markdown extension, for display. */
export function stripMdExt(name: string): string {
  return name.replace(/\.(md|markdown|mdown|mkd)$/i, '')
}

/** Strip any supported note/document extension (.md, .html, etc.), for display. */
export function stripFileExt(name: string): string {
  return name.replace(/\.(md|markdown|mdown|mkd|html|htm)$/i, '')
}

/** Format a file name with or without its extension based on user preference. */
export function formatFileName(name: string, showExtensions: boolean): string {
  return showExtensions ? name : stripFileExt(name)
}

/** True for Markdown files (.md / .markdown / .mdown / .mkd). */
export function isMarkdownPath(filePath: string): boolean {
  return /\.(md|markdown|mdown|mkd)$/i.test(filePath)
}

/** True for HTML files (.html / .htm). */
export function isHtmlPath(filePath: string): boolean {
  return /\.(html|htm)$/i.test(filePath)
}

/** Normalize a user-typed vault path (strip quotes, `file://` URIs, expand `~/`, `\` -> `/`, strip vault root & leading `./` or `/`). */
export function normalizeExplicitPath(raw: string, vaultRoot = '', homeDir = ''): string {
  let s = raw.trim()
  if (
    s.length >= 2 &&
    ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'")))
  ) {
    s = s.slice(1, -1).trim()
  }
  if (/^file:\/\//i.test(s)) {
    s = s.replace(/^file:\/\/localhost/i, '').replace(/^file:\/\//i, '')
    // Windows file:///D:/... -> D:/...
    if (/^\/[A-Za-z]:[\\/]/.test(s)) {
      s = s.slice(1)
    }
    try {
      s = decodeURIComponent(s)
    } catch {
      /* keep raw */
    }
  }
  s = s.replace(/\\/g, '/')
  if (homeDir && (s === '~' || s.startsWith('~/'))) {
    const normHome = homeDir.trim().replace(/\\/g, '/').replace(/\/+$/, '')
    if (normHome) {
      s = s === '~' ? normHome : `${normHome}${s.slice(1)}`
    }
  }
  if (vaultRoot) {
    const normRoot = vaultRoot.trim().replace(/\\/g, '/').replace(/\/+$/, '')
    if (normRoot) {
      const prefix = normRoot + '/'
      const isWinAbs = /^[A-Za-z]:\//.test(normRoot)
      if (isWinAbs) {
        if (s.toLowerCase().startsWith(prefix.toLowerCase())) {
          s = s.slice(prefix.length)
        }
      } else if (s.startsWith(prefix)) {
        s = s.slice(prefix.length)
      }
    }
  }
  return s.replace(/^(?:\.\/)+/, '').replace(/^\/+/, '')
}

/** Parse an explicit quick-open path with optional `:line` or `#heading` suffix. */
export function parseExplicitPathTarget(
  raw: string,
  vaultRoot = '',
  homeDir = '',
): { path: string; line?: number; hash?: string } {
  let s = raw.trim()
  if (
    s.length >= 2 &&
    ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'")))
  ) {
    s = s.slice(1, -1).trim()
  }
  let hash: string | undefined
  const hashIdx = s.indexOf('#')
  if (hashIdx > 0) {
    hash = s.slice(hashIdx + 1) || undefined
    s = s.slice(0, hashIdx)
  }
  let line: number | undefined
  const lineMatch = s.match(/^(.*):(\d+)$/)
  if (lineMatch && lineMatch[1] && !/^[A-Za-z]$/.test(lineMatch[1])) {
    s = lineMatch[1]
    const parsed = Number.parseInt(lineMatch[2], 10)
    if (Number.isFinite(parsed) && parsed > 0) line = parsed
  }
  return {
    path: normalizeExplicitPath(s, vaultRoot, homeDir),
    line,
    hash,
  }
}

/** Build a Burley app URL for opening `target` (`path` or `path#slug`) in a tab. */
export function noteTabUrl(target: string): string {
  const hashIdx = target.indexOf('#')
  const path = hashIdx >= 0 ? target.slice(0, hashIdx) : target
  const hash = hashIdx >= 0 ? target.slice(hashIdx + 1) : ''
  const url = new URL(window.location.href)
  if (path) url.searchParams.set('file', path)
  else url.searchParams.delete('file')
  url.hash = hash ? `#${hash}` : ''
  return url.toString()
}

/** Open a vault note (`path` or `path#slug`) in a new browser tab. */
export function openNoteInNewTab(target: string): void {
  window.open(noteTabUrl(target), '_blank', 'noopener,noreferrer')
}

/** Format a byte count into a human-friendly size string. */
export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let value = bytes
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  if (unit === 0) return `${Math.round(value)} B`
  const formatted = value >= 100 ? value.toFixed(0) : value >= 10 ? value.toFixed(1) : value.toFixed(2)
  return `${formatted.replace(/\.0+$/, '').replace(/(\.\d)0$/, '$1')} ${units[unit]}`
}

const SCHEME = /^[a-zA-Z][a-zA-Z0-9+.-]*:/

/** True for absolute URLs / data URIs that should be left untouched. */
export function isExternalRef(ref: string): boolean {
  return SCHEME.test(ref) || ref.startsWith('//')
}

/**
 * Resolve a relative reference (image, data file, link) against the directory
 * of the currently open file. Returns a clean vault-relative path, or null if
 * the reference is external or escapes the vault root.
 */
export function resolveRelative(currentFile: string, ref: string): string | null {
  if (!ref || isExternalRef(ref)) return null
  let clean = ref.split('#')[0].split('?')[0]
  try {
    clean = decodeURIComponent(clean)
  } catch {
    /* keep raw */
  }
  if (!clean) return null

  const base = dirOf(currentFile)
  const combined = clean.startsWith('/') ? clean.slice(1) : base ? `${base}/${clean}` : clean
  const out: string[] = []
  for (const part of combined.split('/')) {
    if (!part || part === '.') continue
    if (part === '..') {
      if (out.length === 0) return null
      out.pop()
      continue
    }
    out.push(part)
  }
  return out.join('/')
}
