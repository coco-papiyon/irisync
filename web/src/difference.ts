interface Line {
  number: number
  text: string
  noNewline?: boolean
}

interface Row {
  left?: Line
  right?: Line
  changed: boolean
}

interface Hunk {
  header: string
  rows: Row[]
}

export function parseDifference(diff: string): Hunk[] | null {
  if (!diff) return []
  const lines = diff.split('\n')
  if (lines.pop() !== '' || lines[0] !== '--- A' || lines[1] !== '+++ B') return null
  const hunks: Hunk[] = []
  let hunk: Hunk | undefined
  let leftNumber = 0, rightNumber = 0, leftEnd = 0, rightEnd = 0
  let removed: Line[] = [], added: Line[] = [], previous: Line[] = []

  function flush() {
    for (let i = 0; i < Math.max(removed.length, added.length); i++) {
      hunk?.rows.push({ left: removed[i], right: added[i], changed: true })
    }
    removed = []
    added = []
  }

  for (const line of lines.slice(2)) {
    if (line.startsWith('@@')) {
      if (hunk && (leftNumber !== leftEnd || rightNumber !== rightEnd)) return null
      const header = /^@@ -(\d+),(\d+) \+(\d+),(\d+) @@$/.exec(line)
      if (!header) return null
      flush()
      leftNumber = Number(header[1])
      rightNumber = Number(header[3])
      leftEnd = leftNumber + Number(header[2])
      rightEnd = rightNumber + Number(header[4])
      hunk = { header: line, rows: [] }
      hunks.push(hunk)
      previous = []
      continue
    }

    if (!hunk) return null
    if (line === '\\ No newline at end of file' && previous.length) {
      for (const entry of previous) entry.noNewline = true
      continue
    }

    const text = line.slice(1)
    switch (line[0]) {
      case '-': {
        const entry = { number: leftNumber++, text }
        removed.push(entry)
        previous = [entry]
        break
      }
      case '+': {
        const entry = { number: rightNumber++, text }
        added.push(entry)
        previous = [entry]
        break
      }
      case ' ': {
        flush()
        const left = { number: leftNumber++, text }
        const right = { number: rightNumber++, text }
        hunk.rows.push({ left, right, changed: false })
        previous = [left, right]
        break
      }
      default: return null
    }
  }
  if (!hunk || leftNumber !== leftEnd || rightNumber !== rightEnd) return null
  flush()
  return hunks
}
