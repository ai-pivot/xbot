import { useMemo, useState } from 'react'
import {
  Bug,
  ChevronRight,
  Code2,
  Database,
  FileText,
  FlaskConical,
  Gauge,
  Layers,
  Network,
  ShieldCheck,
  Shuffle,
  Target,
  Terminal,
  Wand2,
  type LucideIcon,
} from 'lucide-react'

import { useI18n } from '@/providers/i18n'
import { commands } from '@/lib/commandRouter'
import { insertIntoChat } from '@/lib/chatInputBridge'

interface PromptCardSpec {
  id: string
  icon: LucideIcon
  title: string
  desc: string
  prompt: string
  tint: string
}

export function WelcomePromptDeck({
  compact = false,
  className = '',
}: {
  compact?: boolean
  className?: string
}) {
  const { t } = useI18n()
  const [deckIndex, setDeckIndex] = useState(0)
  const [spinTurns, setSpinTurns] = useState(0)

  const decks = useMemo<PromptCardSpec[][]>(
    () => [
      [
        {
          id: 'review',
          icon: Code2,
          title: t('agent.welcomeCardReviewTitle'),
          desc: t('agent.welcomeCardReviewDesc'),
          prompt: t('agent.welcomeCardReviewPrompt'),
          tint: 'var(--accent)',
        },
        {
          id: 'arch',
          icon: Layers,
          title: t('agent.welcomeCardArchTitle'),
          desc: t('agent.welcomeCardArchDesc'),
          prompt: t('agent.welcomeCardArchPrompt'),
          tint: 'var(--kind-ask-user)',
        },
        {
          id: 'debug',
          icon: Bug,
          title: t('agent.welcomeCardDebugTitle'),
          desc: t('agent.welcomeCardDebugDesc'),
          prompt: t('agent.welcomeCardDebugPrompt'),
          tint: 'var(--kind-decision)',
        },
        {
          id: 'auto',
          icon: Terminal,
          title: t('agent.welcomeCardAutoTitle'),
          desc: t('agent.welcomeCardAutoDesc'),
          prompt: t('agent.welcomeCardAutoPrompt'),
          tint: 'var(--kind-answer)',
        },
      ],
      [
        {
          id: 'refactor',
          icon: Wand2,
          title: t('agent.welcomeCardRefactorTitle'),
          desc: t('agent.welcomeCardRefactorDesc'),
          prompt: t('agent.welcomeCardRefactorPrompt'),
          tint: 'var(--accent)',
        },
        {
          id: 'perf',
          icon: Gauge,
          title: t('agent.welcomeCardPerfTitle'),
          desc: t('agent.welcomeCardPerfDesc'),
          prompt: t('agent.welcomeCardPerfPrompt'),
          tint: 'var(--kind-command)',
        },
        {
          id: 'tests',
          icon: FlaskConical,
          title: t('agent.welcomeCardTestsTitle'),
          desc: t('agent.welcomeCardTestsDesc'),
          prompt: t('agent.welcomeCardTestsPrompt'),
          tint: 'var(--kind-answer)',
        },
        {
          id: 'security',
          icon: ShieldCheck,
          title: t('agent.welcomeCardSecurityTitle'),
          desc: t('agent.welcomeCardSecurityDesc'),
          prompt: t('agent.welcomeCardSecurityPrompt'),
          tint: 'var(--kind-decision)',
        },
      ],
      [
        {
          id: 'api',
          icon: Network,
          title: t('agent.welcomeCardApiTitle'),
          desc: t('agent.welcomeCardApiDesc'),
          prompt: t('agent.welcomeCardApiPrompt'),
          tint: 'var(--kind-report)',
        },
        {
          id: 'sql',
          icon: Database,
          title: t('agent.welcomeCardSqlTitle'),
          desc: t('agent.welcomeCardSqlDesc'),
          prompt: t('agent.welcomeCardSqlPrompt'),
          tint: 'var(--kind-ask-user)',
        },
        {
          id: 'docs',
          icon: FileText,
          title: t('agent.welcomeCardDocsTitle'),
          desc: t('agent.welcomeCardDocsDesc'),
          prompt: t('agent.welcomeCardDocsPrompt'),
          tint: 'var(--accent)',
        },
        {
          id: 'goal',
          icon: Target,
          title: t('agent.welcomeCardGoalTitle'),
          desc: t('agent.welcomeCardGoalDesc'),
          prompt: t('agent.welcomeCardGoalPrompt'),
          tint: '#f59e0b',
        },
      ],
    ],
    [t],
  )

  const cards = decks[deckIndex % decks.length]!

  return (
    <div className={`w-full max-w-2xl text-center ${className}`}>
      <div className="mb-2 flex items-center justify-between px-0.5">
        <span className="font-mono text-[10px] tracking-wider text-text-muted uppercase">
          {deckIndex + 1} / {decks.length}
        </span>
        <button
          type="button"
          data-testid="welcome-prompt-shuffle"
          onClick={() => {
            setDeckIndex((i) => (i + 1) % decks.length)
            setSpinTurns((s) => s + 1)
          }}
          className="group inline-flex cursor-pointer items-center gap-1.5 rounded-full border border-border-subtle bg-bg-secondary/65 px-2.5 py-1 text-[11px] font-medium text-text-secondary transition-spring hover:border-accent/35 hover:bg-bg-elevated hover:text-accent active:scale-95 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
        >
          <Shuffle
            className="size-3 transition-transform duration-300 ease-[cubic-bezier(0.34,1.56,0.64,1)]"
            style={{ transform: `rotate(${spinTurns * 180}deg)` }}
          />
          <span>{t('session.shufflePrompts')}</span>
        </button>
      </div>

      {/* Quick-start prompt cards — sculpted obsidian/porcelain glass tiles */}
      <div className="grid grid-cols-1 gap-2.5 text-left sm:grid-cols-2">
        {cards.map((card) => {
          const Icon = card.icon
          return (
            <button
              key={card.id}
              type="button"
              data-testid={`welcome-prompt-${card.id}`}
              onClick={() => {
                insertIntoChat(card.prompt)
                void commands.execute('input.focus')
              }}
              className="group flex cursor-pointer items-start gap-3 rounded-xl border border-border-subtle bg-bg-secondary/60 p-3 text-left shadow-[var(--shadow-sm)] backdrop-blur-sm transition-spring hover:-translate-y-0.5 hover:border-accent/35 hover:bg-bg-elevated/85 hover:shadow-[var(--shadow-md)] active:scale-[0.99] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/40"
            >
              <span
                className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-lg border"
                style={{
                  background: `color-mix(in srgb, ${card.tint} 12%, transparent)`,
                  borderColor: `color-mix(in srgb, ${card.tint} 22%, transparent)`,
                  color: card.tint,
                }}
              >
                <Icon className="size-4" />
              </span>
              <span className="min-w-0 flex-1">
                <span className="flex items-center justify-between gap-2 text-[13px] font-medium text-text-primary">
                  <span className="truncate">{card.title}</span>
                  <ChevronRight className="size-3.5 shrink-0 text-text-muted opacity-0 transition-all duration-150 group-hover:translate-x-0.5 group-hover:opacity-100" />
                </span>
                <span className="mt-0.5 block line-clamp-2 text-[11.5px] leading-relaxed text-text-muted">
                  {card.desc}
                </span>
              </span>
            </button>
          )
        })}
      </div>

      {/* Onboarding quick actions — preserved with commandRouter wiring */}
      <div
        className={
          compact
            ? 'mx-auto mt-3.5 flex flex-wrap items-center justify-center gap-2 text-xs text-text-secondary'
            : 'mx-auto mt-5 flex max-w-xl flex-col gap-1.5 text-left text-xs text-text-secondary'
        }
      >
        <button
          type="button"
          data-testid="welcome-step-configure"
          onClick={() => void commands.execute('settings.open', { section: 'llm' })}
          className="group flex cursor-pointer items-center gap-1.5 rounded-xl border border-border-subtle bg-bg-secondary/45 px-3 py-1.5 text-left transition-colors hover:border-border hover:bg-bg-tertiary/65"
        >
          <span className={compact ? '' : 'min-w-0 flex-1'}>{t('agent.welcomeStep1')}</span>
          <ChevronRight className="size-3.5 shrink-0 text-text-muted transition-transform group-hover:translate-x-0.5" />
        </button>
        <button
          type="button"
          data-testid="welcome-step-session"
          onClick={() => void commands.execute('session.new')}
          className="group flex cursor-pointer items-center gap-1.5 rounded-xl border border-border-subtle bg-bg-secondary/45 px-3 py-1.5 text-left transition-colors hover:border-border hover:bg-bg-tertiary/65"
        >
          <span className={compact ? '' : 'min-w-0 flex-1'}>{t('agent.welcomeStep2')}</span>
          <ChevronRight className="size-3.5 shrink-0 text-text-muted transition-transform group-hover:translate-x-0.5" />
        </button>
        <button
          type="button"
          data-testid="welcome-step-chat"
          onClick={() => void commands.execute('input.focus')}
          className="group flex cursor-pointer items-center gap-1.5 rounded-xl border border-border-subtle bg-bg-secondary/45 px-3 py-1.5 text-left transition-colors hover:border-border hover:bg-bg-tertiary/65"
        >
          <span className={compact ? '' : 'min-w-0 flex-1'}>{t('agent.welcomeStep3')}</span>
          <ChevronRight className="size-3.5 shrink-0 text-text-muted transition-transform group-hover:translate-x-0.5" />
        </button>
      </div>

      {/* Minimal keyboard shortcut hints */}
      <div className="mt-3.5 flex flex-wrap items-center justify-center gap-x-4 gap-y-1.5 text-[11px] text-text-muted">
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-md border border-border bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-secondary">Alt+N</kbd>
          <span>{t('agent.welcomeShortcutNew')}</span>
        </span>
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-md border border-border bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-secondary">Ctrl+Enter</kbd>
          <span>{t('agent.welcomeShortcutSend')}</span>
        </span>
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-md border border-border bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-secondary">/</kbd>
          <span>{t('agent.welcomeShortcutCommands')}</span>
        </span>
        <span className="inline-flex items-center gap-1.5">
          <kbd className="rounded-md border border-border bg-bg-secondary px-1.5 py-0.5 font-mono text-[10px] text-text-secondary">⌘⇧F</kbd>
          <span>{t('session.timeMachineTitle')}</span>
        </span>
      </div>
    </div>
  )
}
