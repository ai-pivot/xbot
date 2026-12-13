import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import '@testing-library/jest-dom'

import { MarkdownRenderer } from './MarkdownRenderer'

describe('MarkdownRenderer native audio, video, and PDF media cards', () => {
  it('renders native video, audio, and PDF cards from <media> tags and ignores unsafe links', () => {
    const content = [
      'Attached media:',
      '',
      '<media kind="video" name="clip.mp4" url="/api/files/download?key=v1&inline=1" mime="video/mp4" size="42991616" />',
      '<media kind="audio" name="stem.flac" url="/api/files/download?key=a1&inline=1" mime="audio/flac" size="18874368" />',
      '<media kind="pdf" name="spec.pdf" url="/api/files/download?key=p1&inline=1" mime="application/pdf" size="2097152" />',
      '<media kind="video" name="xss" url="javascript:alert(1)" />',
    ].join('\n')

    const { container } = render(<MarkdownRenderer content={content} noDebounce />)

    const videoCard = screen.getByTestId('media-card-video')
    expect(videoCard).toBeInTheDocument()
    const videoEl = videoCard.querySelector('video')
    expect(videoEl).not.toBeNull()
    expect(videoEl?.getAttribute('src')).toBe('/api/files/download?key=v1&inline=1#t=0.1')

    const audioCard = screen.getByTestId('media-card-audio')
    expect(audioCard).toBeInTheDocument()
    const audioEl = audioCard.querySelector('audio')
    expect(audioEl).not.toBeNull()
    expect(audioEl?.getAttribute('src')).toBe('/api/files/download?key=a1&inline=1')

    const pdfCard = screen.getByTestId('media-card-pdf')
    expect(pdfCard).toHaveTextContent('PDF')
    expect(pdfCard).toHaveTextContent('spec.pdf')

    // XSS URL never produces a <video> with javascript: src
    expect(container.querySelectorAll('video')).toHaveLength(1)
  })
})
