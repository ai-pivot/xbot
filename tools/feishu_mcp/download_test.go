package feishu_mcp

import (
	"encoding/json"
	"testing"

	"xbot/tools"
)

func TestDownloadFileTool_RejectsPathTraversalParams(t *testing.T) {
	tool := &DownloadFileTool{}
	ctx := &tools.ToolContext{WorkingDir: t.TempDir()}

	cases := []map[string]string{
		{"message_id": "../evil", "file_key": "file_123", "output_path": "out.bin"},
		{"message_id": "om_123/../../x", "file_key": "file_123", "output_path": "out.bin"},
		{"message_id": "om_123", "file_key": "file_123?foo=bar", "output_path": "out.bin"},
		{"message_id": "om_123", "file_key": "file_123#frag", "output_path": "out.bin"},
		{"message_id": "om_123", "file_key": "..", "output_path": "out.bin"},
		{"message_id": "om_123", "file_key": "file_123", "output_path": "out.bin", "type": "file&evil=1"},
	}

	for _, tc := range cases {
		raw, _ := json.Marshal(tc)
		if _, err := tool.Execute(ctx, string(raw)); err == nil {
			t.Errorf("expected validation error for args %v", tc)
		}
	}
}
