package cli

import (
	"fmt"
	"strings"

	"xbot/protocol"
)

func renderCLINotificationEnvelopes(envs []protocol.NotificationEnvelope, s *cliStyles) string {
	var lines []string
	for _, env := range envs {
		if len(env.Items) > 1 {
			lines = append(lines, s.TextMutedSt.Render(fmt.Sprintf("%s 异步事件 · %d", IconBullet, len(env.Items))))
		}
		for _, item := range env.Items {
			if item.Kind == protocol.NotifyAskAnswer {
				label := "已决策"
				if item.Status == "confirmed" && len(item.Selected) == 0 && item.Note == "" {
					label = "已确认"
				}
				ans := strings.Join(item.Selected, " / ")
				if ans == "" {
					ans = firstCLILine(item.Note)
				}
				if ans == "" {
					ans = firstCLILine(item.Message)
				}
				line := fmt.Sprintf("%s %s", IconCheck, label)
				if item.Title != "" {
					line += " · " + firstCLILine(item.Title)
				}
				if ans != "" {
					line += " → " + ans
				}
				lines = append(lines, s.TextMutedSt.Render(line))
				continue
			}
			title := item.Title
			if title == "" {
				title = string(item.Kind)
			}
			subject := ""
			if item.Kind == protocol.NotifySubAgent && item.Role != "" {
				subject = item.Role
				if item.Instance != "" {
					subject += "/" + item.Instance
				}
			} else if item.Task != "" {
				subject = firstCLILine(item.Task)
			} else if item.Message != "" {
				subject = firstCLILine(item.Message)
			} else if item.ID != "" {
				subject = item.ID
			}
			meta := ""
			if item.ExitCode != nil {
				meta = fmt.Sprintf("exit %d", *item.ExitCode)
			}
			if item.ElapsedMS > 0 {
				dur := formatCLIDurationMs(item.ElapsedMS)
				if meta != "" {
					meta += " · " + dur
				} else {
					meta = dur
				}
			}
			if item.Status != "" {
				if meta != "" {
					meta += " · " + item.Status
				} else {
					meta = item.Status
				}
			}
			prefix := IconBullet
			if item.Status == "error" || item.Status == "killed" || (item.ExitCode != nil && *item.ExitCode != 0) {
				prefix = IconCross
			} else if item.Status == "done" || item.Status == "completed" {
				prefix = IconCheck
			}
			line := fmt.Sprintf("%s %s", prefix, title)
			if subject != "" {
				line += "  " + subject
			}
			if meta != "" {
				line += "  (" + meta + ")"
			}
			lines = append(lines, s.TextMutedSt.Render(line))
		}
	}
	return strings.Join(lines, "\n")
}

func firstCLILine(s string) string {
	for line := range strings.Lines(s) {
		if t := strings.TrimSpace(line); t != "" {
			if len([]rune(t)) > 80 {
				return string([]rune(t)[:80]) + "…"
			}
			return t
		}
	}
	return ""
}

func formatCLIDurationMs(ms int64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", ms)
	}
	sec := float64(ms) / 1000.0
	if sec < 60 {
		return fmt.Sprintf("%.1fs", sec)
	}
	mins := int(sec) / 60
	rem := int(sec) % 60
	if rem == 0 {
		return fmt.Sprintf("%dm", mins)
	}
	return fmt.Sprintf("%dm%ds", mins, rem)
}
