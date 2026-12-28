package serverapp

import (
	"context"
	"fmt"
	"strings"

	"xbot/agent"
	"xbot/channel/web"
	"xbot/protocol"
	"xbot/storage/common"
	"xbot/tools"
)

type interactionBroadcaster interface {
	BroadcastAskUpdated(card *protocol.AskCard)
	BroadcastArtifactUpdated(channel, chatID string, art *protocol.SessionArtifact, deletedID string)
	BroadcastReviewCommentsUpdated(channel, chatID string, ev *protocol.ReviewCommentEvent)
}

type interactionStoreProvider interface {
	Interactions() common.InteractionStore
}

// wireInteractionCallbacks connects SQLite v84 InteractionService to WebCallbacks
// and registers the runtime hooks for AskUserTool and WriteArtifactTool.
func wireInteractionCallbacks(ag *agent.Agent, broadcaster any) *web.InteractionCallbacks {
	if ag == nil || ag.MultiSession() == nil {
		return nil
	}
	provider, ok := ag.MultiSession().Store().(interactionStoreProvider)
	if !ok {
		return nil
	}
	svc := provider.Interactions()
	if svc == nil {
		return nil
	}
	ib, _ := broadcaster.(interactionBroadcaster)

	tools.SetInteractionHooks(
		func(card protocol.AskCard) (*protocol.AskCard, error) {
			created, err := svc.CreateAsk(card)
			if err != nil {
				return nil, err
			}
			if ib != nil {
				ib.BroadcastAskUpdated(created)
			}
			return created, nil
		},
		func(in tools.ArtifactWriteInput) (*protocol.SessionArtifact, error) {
			art, err := svc.UpsertArtifact(common.UpsertArtifactInput{
				Channel:         in.Channel,
				ChatID:          in.ChatID,
				RootChannel:     in.RootChannel,
				RootChatID:      in.RootChatID,
				OriginAgent:     in.OriginAgent,
				Slug:            in.Slug,
				Title:           in.Title,
				Summary:         in.Summary,
				FileName:        in.FileName,
				MimeType:        in.MimeType,
				Content:         in.Content,
				SourcePath:      in.SourcePath,
				RequestFeedback: in.RequestFeedback,
			})
			if err != nil {
				return nil, err
			}
			if ib != nil {
				ib.BroadcastArtifactUpdated(art.Channel, art.ChatID, art, "")
				if art.RootChannel != "" && art.RootChatID != "" &&
					(art.RootChannel != art.Channel || art.RootChatID != art.ChatID) {
					ib.BroadcastArtifactUpdated(art.RootChannel, art.RootChatID, art, "")
				}
			}
			return art, nil
		},
	)

	return &web.InteractionCallbacks{
		ListAsks:                   svc.ListAsks,
		CountPendingAsks:           svc.CountPendingAsks,
		GetAsk:                     svc.GetAsk,
		RespondAsk:                 svc.RespondAsk,
		ListArtifacts:              svc.ListArtifacts,
		ListArtifactsWithSubAgents: svc.ListArtifactsWithSubAgents,
		GetArtifact:                svc.GetArtifact,
		ListRevisions:              svc.ListArtifactRevisions,
		ResolveArtifactPath:        svc.ResolveArtifactDiskPath,
		UpdateReviewStatus:         svc.UpdateArtifactReviewStatus,
		DeleteArtifact:             svc.DeleteArtifact,
		ListComments:               svc.ListReviewComments,
		CreateComment:              svc.CreateReviewComment,
		UpdateComment:              svc.UpdateReviewComment,
		DeleteComment:              svc.DeleteReviewComment,
		SubmitComments:             svc.SubmitReviewComments,
		DispatchToAgentSession: func(ctx context.Context, agentKey, content, senderID string) error {
			return ag.ContinueInteractiveSession(ctx, agentKey, content, senderID)
		},
		DispatchAskAnswerToAgentSession: func(ctx context.Context, agentKey string, card *protocol.AskCard, content, senderID string) error {
			var extra map[string]string
			if encoded := protocol.EncodeNotificationEnvelope(protocol.BuildAskAnswerNotification(card)); encoded != "" {
				extra = map[string]string{protocol.MetadataNotificationPayload: encoded}
			}
			return ag.ContinueInteractiveSessionWithMetadata(ctx, agentKey, content, senderID, extra)
		},
		DeliverAskAnswerToOrigin: func(ctx context.Context, card *protocol.AskCard, prompt, senderID string) error {
			if card == nil || strings.TrimSpace(card.OriginSession) == "" {
				return fmt.Errorf("missing origin session")
			}
			if card.CorrelationID != "" {
				tools.CompleteInteractionTask(strings.TrimSpace(card.CorrelationID), card.Status, prompt)
			}
			var extra map[string]string
			if encoded := protocol.EncodeNotificationEnvelope(protocol.BuildAskAnswerNotification(card)); encoded != "" {
				extra = map[string]string{protocol.MetadataNotificationPayload: encoded}
			}
			return ag.ContinueInteractiveSessionWithMetadata(ctx, card.OriginSession, prompt, senderID, extra)
		},
	}
}

// mirrorLegacyUserBoardToInteractions translates legacy SendMessage(to="user")
// calls into the new AskCard / SessionArtifact primitives so old prompts and
// subagents seamlessly surface in the new UI.
func mirrorLegacyUserBoardToInteractions(ag *agent.Agent, broadcaster any, channel, chatID, senderID string, in protocol.StructuredMessageInput) {
	if ag == nil || ag.MultiSession() == nil {
		return
	}
	provider, ok := ag.MultiSession().Store().(interactionStoreProvider)
	if !ok {
		return
	}
	svc := provider.Interactions()
	if svc == nil {
		return
	}
	ib, _ := broadcaster.(interactionBroadcaster)
	kind := strings.ToLower(strings.TrimSpace(in.Kind))

	switch kind {
	case "ask_user", "approval":
		title := strings.TrimSpace(structuredPayloadString(in.Payload, "title"))
		prompt := strings.TrimSpace(in.Text)
		var opts []protocol.AskOption
		mode := "confirm"
		if qs, ok := in.Payload["questions"].([]any); ok && len(qs) > 0 {
			if first, ok := qs[0].(map[string]any); ok {
				if qText, ok := first["question"].(string); ok && strings.TrimSpace(qText) != "" {
					if prompt == "" {
						prompt = strings.TrimSpace(qText)
					}
					if title == "" {
						title = strings.TrimSpace(qText)
					}
				}
				if rawOpts, ok := first["options"].([]any); ok {
					for i, ro := range rawOpts {
						switch ov := ro.(type) {
						case string:
							opts = append(opts, protocol.AskOption{ID: fmt.Sprintf("opt_%d", i+1), Label: ov})
						case map[string]any:
							lbl, _ := ov["label"].(string)
							desc, _ := ov["description"].(string)
							if lbl != "" {
								opts = append(opts, protocol.AskOption{ID: fmt.Sprintf("opt_%d", i+1), Label: lbl, Description: desc})
							}
						}
					}
					if len(opts) > 0 {
						mode = "single"
					}
				}
			}
		}
		if title == "" {
			title = "Decision Required"
		}
		if card, err := svc.CreateAsk(protocol.AskCard{
			Channel:       channel,
			ChatID:        chatID,
			SenderID:      senderID,
			Title:         title,
			Prompt:        prompt,
			Mode:          mode,
			Options:       opts,
			OriginSession: strings.TrimSpace(in.OriginSession),
			OriginAgent:   strings.TrimSpace(in.OriginAgent),
			CorrelationID: strings.TrimSpace(in.CorrelationID),
		}); err == nil && ib != nil {
			ib.BroadcastAskUpdated(card)
		}

	case "report", "brief":
		title := strings.TrimSpace(structuredPayloadString(in.Payload, "title"))
		if title == "" {
			title = "Report"
		}
		body := strings.TrimSpace(in.Text)
		if summary := strings.TrimSpace(structuredPayloadString(in.Payload, "summary")); summary != "" && body == "" {
			body = summary
		}
		if body == "" {
			return
		}
		if art, err := svc.UpsertArtifact(common.UpsertArtifactInput{
			Channel:  channel,
			ChatID:   chatID,
			Title:    title,
			FileName: title + ".md",
			Content:  []byte(body),
		}); err == nil && ib != nil {
			ib.BroadcastArtifactUpdated(art.Channel, art.ChatID, art, "")
		}
	}
}
