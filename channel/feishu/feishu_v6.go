package feishu

import (
	"encoding/json"
	"fmt"
	"strings"

	"xbot/protocol"
)

// BuildAskCardJSON builds an interactive Feishu card JSON payload for a v6
// AskCard so Feishu users can answer confirmations or selections directly
// from Feishu, routing back through the unified v6 InteractionStore.
func BuildAskCardJSON(ask *protocol.AskCard) (string, error) {
	if ask == nil {
		return "", fmt.Errorf("nil ask card")
	}
	headerTemplate := "blue"
	switch strings.ToLower(ask.Severity) {
	case "warning":
		headerTemplate = "orange"
	case "danger":
		headerTemplate = "red"
	}

	var elements []map[string]any
	if ask.OriginAgent != "" {
		elements = append(elements, map[string]any{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": fmt.Sprintf("🤖 **来源子代理**: `%s`", ask.OriginAgent),
			},
		})
	}
	if strings.TrimSpace(ask.Prompt) != "" {
		elements = append(elements, map[string]any{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": ask.Prompt,
			},
		})
	}

	var actions []map[string]any
	if len(ask.Options) > 0 {
		for idx, opt := range ask.Options {
			btnType := "default"
			if opt.Recommended || idx == 0 {
				btnType = "primary"
			}
			actions = append(actions, map[string]any{
				"tag":  "button",
				"type": btnType,
				"text": map[string]any{
					"tag":     "plain_text",
					"content": opt.Label,
				},
				"value": map[string]any{
					"xbot_v6_action": "respond_ask",
					"ask_id":         ask.ID,
					"action":         "confirm",
					"option_id":      opt.ID,
				},
			})
		}
	} else {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "primary",
			"text": map[string]any{
				"tag":     "plain_text",
				"content": "确认",
			},
			"value": map[string]any{
				"xbot_v6_action": "respond_ask",
				"ask_id":         ask.ID,
				"action":         "confirm",
			},
		})
	}
	actions = append(actions, map[string]any{
		"tag":  "button",
		"type": "default",
		"text": map[string]any{
			"tag":     "plain_text",
			"content": "忽略",
		},
		"value": map[string]any{
			"xbot_v6_action": "respond_ask",
			"ask_id":         ask.ID,
			"action":         "dismiss",
		},
	})

	elements = append(elements, map[string]any{
		"tag":     "action",
		"actions": actions,
	})

	card := map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
		},
		"header": map[string]any{
			"template": headerTemplate,
			"title": map[string]any{
				"tag":     "plain_text",
				"content": ask.Title,
			},
		},
		"elements": elements,
	}
	b, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// BuildArtifactCardJSON builds a Feishu card notification for a v6
// SessionArtifact with an optional Proceed action button when feedback is
// requested.
func BuildArtifactCardJSON(art *protocol.SessionArtifact, webBaseURL string) (string, error) {
	if art == nil {
		return "", fmt.Errorf("nil artifact")
	}
	var md strings.Builder
	fmt.Fprintf(&md, "**类型**: `%s` · **版本**: `v%d`", art.Kind, art.Version)
	if art.OriginAgent != "" {
		fmt.Fprintf(&md, " · 🤖 `%s`", art.OriginAgent)
	}
	if strings.TrimSpace(art.Summary) != "" {
		fmt.Fprintf(&md, "\n\n%s", art.Summary)
	}

	elements := []map[string]any{
		{
			"tag": "div",
			"text": map[string]any{
				"tag":     "lark_md",
				"content": md.String(),
			},
		},
	}

	var actions []map[string]any
	if art.RequestFeedback {
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "primary",
			"text": map[string]any{
				"tag":     "plain_text",
				"content": "批准并继续 (Proceed)",
			},
			"value": map[string]any{
				"xbot_v6_action": "proceed_artifact",
				"artifact_id":    art.ID,
			},
		})
	}
	if strings.TrimSpace(webBaseURL) != "" {
		url := strings.TrimRight(webBaseURL, "/") + "/?artifact=" + art.ID
		actions = append(actions, map[string]any{
			"tag":  "button",
			"type": "default",
			"text": map[string]any{
				"tag":     "plain_text",
				"content": "在 Web 中查看",
			},
			"url": url,
		})
	}
	if len(actions) > 0 {
		elements = append(elements, map[string]any{
			"tag":     "action",
			"actions": actions,
		})
	}

	card := map[string]any{
		"config": map[string]any{"wide_screen_mode": true},
		"header": map[string]any{
			"template": "indigo",
			"title": map[string]any{
				"tag":     "plain_text",
				"content": "📄 " + art.Title,
			},
		},
		"elements": elements,
	}
	b, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(b), nil
}
