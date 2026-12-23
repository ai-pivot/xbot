import { describe, expect, it, vi } from 'vitest'

// Avoid pulling the heavy monaco-editor worker bundle into jsdom tests.
vi.mock('./monacoEnv', () => ({}))
vi.mock('@monaco-editor/react', () => ({
  default: () => null,
  DiffEditor: () => null,
}))

import { buildMonacoModelPath, configureMonacoTypeScript } from './MonacoEditor'

describe('MonacoEditor TSX/JSX configuration', () => {
  it('enables ReactJSX, preserves TS ScriptKind for .mts/.cts, and disables semantic validation', () => {
    const tsSetCompiler = vi.fn()
    const tsSetDiagnostics = vi.fn()
    const jsSetCompiler = vi.fn()
    const jsSetDiagnostics = vi.fn()

    const fakeMonaco = {
      typescript: {
        ScriptTarget: { ESNext: 99 },
        ModuleKind: { ESNext: 99 },
        ModuleResolutionKind: { NodeJs: 2 },
        JsxEmit: { ReactJSX: 4 },
        typescriptDefaults: {
          setCompilerOptions: tsSetCompiler,
          setDiagnosticsOptions: tsSetDiagnostics,
        },
        javascriptDefaults: {
          setCompilerOptions: jsSetCompiler,
          setDiagnosticsOptions: jsSetDiagnostics,
        },
      },
    } as unknown as typeof import('monaco-editor')

    configureMonacoTypeScript(fakeMonaco)
    // Idempotent on the same monaco instance
    configureMonacoTypeScript(fakeMonaco)

    expect(tsSetCompiler).toHaveBeenCalledTimes(1)
    expect(tsSetCompiler).toHaveBeenCalledWith(
      expect.objectContaining({
        jsx: 4,
        allowJs: false,
        allowNonTsExtensions: true,
      }),
    )
    expect(jsSetCompiler).toHaveBeenCalledTimes(1)
    expect(jsSetCompiler).toHaveBeenCalledWith(
      expect.objectContaining({
        jsx: 4,
        allowJs: true,
      }),
    )
    expect(tsSetDiagnostics).toHaveBeenCalledWith({
      noSemanticValidation: true,
      noSyntaxValidation: false,
    })
    expect(jsSetDiagnostics).toHaveBeenCalledWith({
      noSemanticValidation: true,
      noSyntaxValidation: false,
    })
  })

  it('builds unique extension-preserving model URIs with lowercase ext and safe encoding', () => {
    const uri = buildMonacoModelPath(':r1:', '/workspace/src/app-shell.tsx')
    expect(uri).toBe('file:///xbot-r1/workspace/src/app-shell.tsx')
    expect(uri?.endsWith('.tsx')).toBe(true)

    const upper = buildMonacoModelPath(':r1:', '/workspace/App.TSX')
    expect(upper).toBe('file:///xbot-r1/workspace/App.tsx')

    const special = buildMonacoModelPath(':r1:', '/workspace/my dir/a#1?b.tsx')
    expect(special).toBe('file:///xbot-r1/workspace/my%20dir/a%231%3Fb.tsx')
    expect(special?.endsWith('.tsx')).toBe(true)

    const orig = buildMonacoModelPath(':r2:', 'components/app-shell.tsx', 'orig')
    const mod = buildMonacoModelPath(':r2:', 'components/app-shell.tsx', 'mod')
    expect(orig).toBe('file:///xbot-r2-orig/components/app-shell.tsx')
    expect(mod).toBe('file:///xbot-r2-mod/components/app-shell.tsx')
    expect(orig).not.toBe(mod)

    expect(buildMonacoModelPath(':r3:', '')).toBeUndefined()
  })
})
