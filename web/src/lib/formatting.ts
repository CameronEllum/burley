import { EditorSelection, type Extension } from '@codemirror/state'
import { keymap, type EditorView } from '@codemirror/view'
import { readOnlyFacet } from './cm'

function isEditable(view: EditorView): boolean {
  return !view.state.readOnly && !view.state.facet(readOnlyFacet)
}

function toggleWrap(view: EditorView, open: string, close = open): boolean {
  if (!isEditable(view)) return false

  const tr = view.state.changeByRange((range) => {
    const doc = view.state.doc
    const { from, to } = range
    const openLen = open.length
    const closeLen = close.length

    // Case 1: delimiters sit immediately outside the selection/caret.
    if (
      from >= openLen &&
      to + closeLen <= doc.length &&
      doc.sliceString(from - openLen, from) === open &&
      doc.sliceString(to, to + closeLen) === close
    ) {
      return {
        changes: [
          { from: from - openLen, to: from, insert: '' },
          { from: to, to: to + closeLen, insert: '' },
        ],
        range: EditorSelection.range(from - openLen, to - openLen),
      }
    }

    // Case 2: selection includes the delimiters.
    const selected = doc.sliceString(from, to)
    if (
      to - from >= openLen + closeLen &&
      selected.startsWith(open) &&
      selected.endsWith(close)
    ) {
      const inner = selected.slice(openLen, selected.length - closeLen)
      return {
        changes: { from, to, insert: inner },
        range: EditorSelection.range(from, from + inner.length),
      }
    }

    // Case 3: wrap selection or insert empty delimiter pair.
    return {
      changes: [
        { from, insert: open },
        { from: to, insert: close },
      ],
      range: EditorSelection.range(from + openLen, to + openLen),
    }
  })

  view.dispatch(tr, { userEvent: 'input' })
  return true
}

function insertLink(view: EditorView): boolean {
  if (!isEditable(view)) return false

  const tr = view.state.changeByRange((range) => {
    const { from, to } = range
    const selected = view.state.doc.sliceString(from, to)
    if (from === to) {
      return {
        changes: { from, to, insert: '[]()' },
        range: EditorSelection.cursor(from + 1),
      }
    }
    const insert = `[${selected}]()`
    return {
      changes: { from, to, insert },
      range: EditorSelection.cursor(from + selected.length + 3),
    }
  })

  view.dispatch(tr, { userEvent: 'input' })
  return true
}

export const formattingKeymap: Extension = keymap.of([
  { key: 'Mod-b', run: (view) => toggleWrap(view, '**') },
  { key: 'Mod-i', run: (view) => toggleWrap(view, '*') },
  { key: 'Mod-e', run: (view) => toggleWrap(view, '`') },
  { key: 'Mod-k', run: insertLink },
  { key: 'Mod-Shift-x', run: (view) => toggleWrap(view, '~~') },
  { key: 'Mod-Shift-h', run: (view) => toggleWrap(view, '==') },
])
