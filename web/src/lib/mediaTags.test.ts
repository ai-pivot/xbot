import { describe, expect, it } from 'vitest'

import { formatMediaSize, isSafeMediaUrl, parseMediaSegments } from './mediaTags'

describe('mediaTags parsing and security', () => {
  it('parses video, audio, and pdf media tags alongside markdown text', () => {
    const content = [
      'Check out these artifacts:',
      '',
      '<media kind="video" name="demo.mp4" url="/api/files/download?key=k1&inline=1" mime="video/mp4" size="41943040" />',
      '<media kind="audio" name="voice.flac" url="/api/files/download?key=k2&inline=1" mime="audio/flac" size="18874368" />',
      '<media kind="pdf" name="spec.pdf" url="/api/files/download?key=k3&inline=1" mime="application/pdf" size="2097152" />',
    ].join('\n')

    const segs = parseMediaSegments(content)
    expect(segs).toHaveLength(4)
    expect(segs[0]).toEqual({ type: 'markdown', text: 'Check out these artifacts:' })
    expect(segs[1]).toEqual({
      type: 'media',
      media: {
        tag: 'media',
        kind: 'video',
        name: 'demo.mp4',
        url: '/api/files/download?key=k1&inline=1',
        mime: 'video/mp4',
        size: 41943040,
        durationSec: undefined,
      },
    })
    expect(segs[2].type).toBe('media')
    expect(segs[3].type).toBe('media')
  })

  it('deduplicates trailing <file> tags that match an explicit <media> tag', () => {
    const content = [
      '<media kind="video" name="demo.mp4" url="/api/files/download?key=uploads%2Fa.mp4&inline=1" mime="video/mp4" size="1024" />',
      '',
      '<file name="demo.mp4" url="https://oss.example.com/signed?key=uploads%2Fa.mp4" size="1024" />',
    ].join('\n')

    const segs = parseMediaSegments(content)
    expect(segs).toHaveLength(1)
    expect(segs[0].type).toBe('media')
  })

  it('ignores <media> and <file> tags inside fenced or inline code blocks', () => {
    const content = 'Example inline `<media kind="video" name="x" url="/api/files/download?key=1" />`\n\n```xml\n<media kind="pdf" name="a.pdf" url="/api/files/download?key=2" />\n```'
    const segs = parseMediaSegments(content)
    expect(segs).toEqual([{ type: 'markdown', text: content }])
  })

  it('rejects javascript: and data: XSS URLs safely', () => {
    expect(isSafeMediaUrl('javascript:alert(1)')).toBe(false)
    expect(isSafeMediaUrl('data:text/html,<script>alert(1)</script>')).toBe(false)
    expect(isSafeMediaUrl('/api/files/download?key=abc&inline=1')).toBe(true)
    expect(isSafeMediaUrl('https://cdn.example.com/file.pdf')).toBe(true)

    const xss = '<media kind="video" name="bad" url="javascript:alert(1)" />'
    const segs = parseMediaSegments(xss)
    expect(segs).toEqual([{ type: 'markdown', text: xss }])
  })

  it('formats media byte sizes cleanly', () => {
    expect(formatMediaSize(512)).toBe('512 B')
    expect(formatMediaSize(2048)).toBe('2 KB')
    expect(formatMediaSize(41 * 1024 * 1024)).toBe('41 MB')
  })
})
