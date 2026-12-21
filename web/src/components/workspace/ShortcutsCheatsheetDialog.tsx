import { Keyboard } from 'lucide-react'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'

interface ShortcutEntry {
  keys: string[]
  label: string
  section: string
}

const SHORTCUTS: ShortcutEntry[] = [
  { section: 'Navigation', keys: ['⌘', 'K'], label: 'Command Palette / Quick Actions' },
  { section: 'Navigation', keys: ['⌘', 'P'], label: 'Quick Open File' },
  { section: 'Navigation', keys: ['⌘', '⇧', 'F'], label: 'Session Time Machine (Full-History Search)' },
  { section: 'Navigation', keys: ['⌘', '⌥', 'N'], label: 'New Session' },
  { section: 'Workspace', keys: ['⌘', 'B'], label: 'Toggle Left Sidebar' },
  { section: 'Workspace', keys: ['⌘', 'J'], label: 'Toggle Right Drawer / Artifacts' },
  { section: 'Workspace', keys: ['⌘', 'S'], label: 'Save Active File (FilePanel)' },
  { section: 'Workspace', keys: ['⌘', ','], label: 'Open Settings' },
  { section: 'Review & Chat', keys: ['J', '/', 'K'], label: 'Next / Previous File in Review' },
  { section: 'Review & Chat', keys: ['Alt', '/'], label: 'Focus Composer Input' },
  { section: 'Review & Chat', keys: ['⌘', '/'], label: 'Show Keyboard Shortcuts' },
]

export function ShortcutsCheatsheetDialog({
  open,
  onOpenChange,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
}) {
  const sections = ['Navigation', 'Workspace', 'Review & Chat']

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-lg rounded-2xl border border-border bg-bg-elevated p-0 shadow-xl">
        <DialogHeader className="border-b border-border-subtle px-5 py-3.5">
          <DialogTitle className="flex items-center gap-2 text-sm font-semibold text-text-primary">
            <Keyboard className="size-4 text-accent" />
            <span>Keyboard Shortcuts</span>
          </DialogTitle>
          <DialogDescription className="sr-only">
            Workspace keyboard shortcuts cheatsheet
          </DialogDescription>
        </DialogHeader>
        <div className="max-h-[65vh] space-y-4 overflow-y-auto px-5 py-4">
          {sections.map((sec) => (
            <div key={sec}>
              <div className="mb-2 text-[10.5px] font-semibold tracking-wider text-text-muted uppercase">
                {sec}
              </div>
              <div className="space-y-1.5">
                {SHORTCUTS.filter((s) => s.section === sec).map((entry) => (
                  <div
                    key={entry.label}
                    className="flex items-center justify-between gap-3 rounded-lg px-2 py-1 text-xs hover:bg-bg-secondary/60"
                  >
                    <span className="text-text-secondary">{entry.label}</span>
                    <div className="flex items-center gap-1">
                      {entry.keys.map((k, idx) => (
                        <kbd
                          key={`${entry.label}-${idx}`}
                          className="rounded border border-border bg-bg-secondary px-1.5 py-0.5 font-mono text-[10.5px] font-medium text-text-primary shadow-2xs"
                        >
                          {k}
                        </kbd>
                      ))}
                    </div>
                  </div>
                ))}
              </div>
            </div>
          ))}
        </div>
      </DialogContent>
    </Dialog>
  )
}
