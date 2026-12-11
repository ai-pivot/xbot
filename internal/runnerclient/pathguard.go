package runnerclient

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PathGuard 封装路径验证逻辑。
type PathGuard struct {
	// Workspace 工作区根路径
	Workspace string
	// FullControl 禁用所有路径限制
	FullControl bool
	// DockerMode Docker 模式下仅做字符串级前缀检查
	DockerMode bool
}

// Validate 检查 path 是否在 workspace 内，不在则返回错误。
// FullControl 为 true 时跳过所有检查。
// DockerMode 时仅做字符串级目录边界检查（不 EvalSymlinks，因为容器路径不在宿主机）。
func (pg *PathGuard) Validate(path string) error {
	if pg.FullControl {
		return nil
	}

	ws := filepath.Clean(pg.Workspace)
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		cleaned = filepath.Join(ws, cleaned)
	}

	if pg.DockerMode {
		if !isWithinWorkspace(cleaned, ws) {
			return fmt.Errorf("path %q escapes workspace %q", path, ws)
		}
		return nil
	}

	// Native 模式：向上递归查找最近存在的祖先目录并做 EvalSymlinks（含悬空 symlink 检测）
	real, err := resolveRealPath(cleaned)
	if err != nil {
		return fmt.Errorf("resolve path %q: %w", path, err)
	}
	realWS, err := resolveRealPath(ws)
	if err != nil {
		return fmt.Errorf("resolve workspace %q: %w", ws, err)
	}

	if !isWithinWorkspace(real, realWS) {
		return fmt.Errorf("path %q (resolved to %q) escapes workspace %q", path, real, realWS)
	}
	return nil
}

// isWithinWorkspace checks whether target is equal to ws or strictly inside ws,
// preventing sibling prefix bypasses like /workspace2 matching /workspace.
func isWithinWorkspace(target, ws string) bool {
	if ws == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	cleanWS := filepath.Clean(ws)
	if cleanTarget == cleanWS {
		return true
	}
	if cleanWS == string(filepath.Separator) {
		return strings.HasPrefix(cleanTarget, cleanWS)
	}
	return strings.HasPrefix(cleanTarget, cleanWS+string(filepath.Separator))
}

// resolveRealPath resolves symlinks in p by walking up to the nearest existing
// ancestor (using os.Lstat so dangling symlinks are detected via os.Readlink)
// and rejoining non-existent trailing path components.
func resolveRealPath(p string) (string, error) {
	return resolveRealPathDepth(p, 0)
}

func resolveRealPathDepth(p string, depth int) (string, error) {
	const maxSymlinkDepth = 40
	if depth > maxSymlinkDepth {
		return "", fmt.Errorf("too many levels of symbolic links: %s", p)
	}
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved, nil
	}

	cur := clean
	var tail []string
	for {
		fi, err := os.Lstat(cur)
		if err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				target, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", fmt.Errorf("read symlink %s: %w", cur, rerr)
				}
				if !filepath.IsAbs(target) {
					parentReal, perr := resolveRealPathDepth(filepath.Dir(cur), depth+1)
					if perr != nil {
						return "", perr
					}
					target = filepath.Join(parentReal, target)
				}
				resolvedTarget, rerr := resolveRealPathDepth(target, depth+1)
				if rerr != nil {
					return "", rerr
				}
				parts := append([]string{resolvedTarget}, tail...)
				return filepath.Clean(filepath.Join(parts...)), nil
			}
			resolvedCur, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				return "", rerr
			}
			parts := append([]string{resolvedCur}, tail...)
			return filepath.Clean(filepath.Join(parts...)), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

// SafePath 返回清理并验证后的绝对路径。
// FullControl 为 true 时仅返回清理后的路径。
func (pg *PathGuard) SafePath(path string) (string, error) {
	ws := pg.Workspace
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		cleaned = filepath.Join(ws, cleaned)
	}
	if err := pg.Validate(path); err != nil {
		return "", err
	}
	return cleaned, nil
}
