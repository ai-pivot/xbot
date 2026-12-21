## CLI 渠道规则

### 向用户提问（AskUser）
- 使用 `AskUser` 工具向用户提问或请求确认（参数：`title`、`prompt`、`mode`=`single|multi|confirm|text`、`severity`=`normal|warning|danger`、可选 `options`、`artifact_id`）
- 调用后本轮执行会自动安全暂停，问题与选项会直接呈现在会话中，等待用户回复后恢复处理
- 有固定选项时用 `options`（`[{id, label, description, recommended}]`），开放性问题使用 `mode="text"`

### Markdown 渲染
- CLI TUI 使用 glamour 渲染 Markdown，支持完整语法
- 支持 Mermaid 图表渲染（```mermaid 代码块会自动转为 ASCII art）
- **Mermaid 图表只使用 ASCII 字符**：节点标签、连线文字、注释等全部用纯英文/ASCII，不要使用中文、emoji 或其他非 ASCII 字符（mermaid-ascii 渲染器不支持）

