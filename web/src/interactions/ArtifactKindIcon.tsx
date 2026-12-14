import {
  Code2,
  FileCode2,
  FileSpreadsheet,
  FileText,
  Film,
  Image as ImageIcon,
  Music,
} from 'lucide-react'
import type { ArtifactKind } from '@/interactions/types'
import { cn } from '@/lib/utils'

export function ArtifactKindIcon({ kind, className }: { kind: ArtifactKind | string; className?: string }) {
  switch (kind) {
    case 'markdown':
      return <FileText className={cn('size-3.5 text-indigo-500 dark:text-indigo-400', className)} />
    case 'image':
      return <ImageIcon className={cn('size-3.5 text-emerald-600 dark:text-emerald-400', className)} />
    case 'html':
      return <Code2 className={cn('size-3.5 text-violet-500 dark:text-violet-400', className)} />
    case 'csv':
      return <FileSpreadsheet className={cn('size-3.5 text-slate-500 dark:text-slate-400', className)} />
    case 'audio':
      return <Music className={cn('size-3.5 text-amber-500 dark:text-amber-400', className)} />
    case 'video':
      return <Film className={cn('size-3.5 text-rose-500 dark:text-rose-400', className)} />
    default:
      return <FileCode2 className={cn('size-3.5 text-sky-500 dark:text-sky-400', className)} />
  }
}
