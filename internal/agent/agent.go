// Package agent Agent Core - 对话管理和 LLM 调度
//
// Phase 17-A：Agent Core 不再 import 任何 internal/game/plugins/* 子包。
//   - gameManager 上的插件通过 game.GameContextRenderer / game.ToolContributor
//     / game.SetupReceiver 等可选接口做协作
//   - 知识库以 any 形式存放在 knowledgeProvider，注入插件时由插件自行
//     type-assert 到自己需要的接口（保持 #2.2 边界）
//   - GameContextPreparer 简化为 ~30 行包装，委托给插件的 Renderer
package agent

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/lipipi/aurora/internal/config"
	"github.com/lipipi/aurora/internal/errors"
	"github.com/lipipi/aurora/internal/game"
	"github.com/lipipi/aurora/internal/input"
	"github.com/lipipi/aurora/internal/log"
	"github.com/lipipi/aurora/internal/llm"
	"github.com/lipipi/aurora/internal/screenshot"
	"github.com/lipipi/aurora/internal/tool"
	tools "github.com/lipipi/aurora/internal/tool/tools"
)

// Message 对话消息
type Message struct {
	Role    llm.Role `json:"role"`
	Content string   `json:"content"`
	// ScreenshotAttached true 表示本轮附带截图（追问轮重新截图，图片不写入历史）
	// Phase 12 引入；游戏检测路径使用。Phase 17-B 工具调用也使用此字段。
	ScreenshotAttached bool `json:"screenshot_attached,omitempty"`
	// Images 多模态图片输入（Phase 17-B）。
	// 工具调用（如 capture_screenshot）返回图片时填充此字段；
	// convertMessages 会透传到 llm.ChatMessage.Images。
	// json:"-" 避免序列化到对话历史 JSON（图片数据太大）。
	Images []llm.ImageContent `json:"-"`
	// ToolCalls assistant 消息携带的工具调用请求（OpenAI function calling）
	ToolCalls []llm.ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID 工具结果消息关联的工具调用 ID（role=tool 时必填）
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// ChatOptions 单次 LLM 请求的附加选项
//
// 不同于 llm.ChatCompletionRequest 本身；这是 Agent 层累积的"额外上下文"。
// onUserInput → ChatStream 时把 ExtraSystemPrompt 拼到单次 system 副本，图片
// 挂到最后一条 user 消息副本。不影响对话历史。
type ChatOptions struct {
	// ExtraSystemPrompt 拼接到 system prompt 尾部（单次副本）
	ExtraSystemPrompt string
	// ImageDataURIs 截图 data URI 列表（追问轮重新截新图）
	ImageDataURIs []string
}

// Conversation 对话
type Conversation struct {
	ID      string    `json:"id"`
	Messages []Message `json:"messages"`
}

// PostResponseHook 响应完成后的钩子（用于触发 TTS 等）
type PostResponseHook func(text string)

// Agent Agent 核心 - 管理对话状态，调度 LLM
type Agent struct {
	llmProvider        llm.LLMProvider
	screenshotProvider  screenshot.ScreenshotProvider
	toolRegistry       *tool.ToolRegistry
	conversations       []Conversation
	currentConv         *Conversation
	systemPrompt        string
	enableTools         bool
	mu                  sync.RWMutex
	postResponseHook    PostResponseHook // 流式响应完成时调用，传入完整文本

	// Phase 12 起引入的 game-side wiring：
	// gameManager → 所有游戏插件注册中心；GetGameContext() 走它
	// knowledgeProvider → 上游 KB（Phase 17-A 改为 any；具体接口由插件 type-assert）
	// gameContextPreparer → 薄包装，委托给实现 game.GameContextRenderer 的插件
	// screenshotOnDetect → 触发截图的开关（PT 等游戏检测路径）
	gameManager         *game.Manager
	screenshotOnDetect  bool
	knowledgeProvider   any
	gameContextPreparer *GameContextPreparer
}

var (
	agentInstance *Agent
)

// Init 初始化 Agent
func Init(cfg config.Config) errors.AppError {
	log.Debug("Initializing Agent Core...")

	// Phase 5: 初始化 Overlay 运行时可见性（独立于 config.Overlay.Enabled 持久化态）
	initOverlayVisibleState()

	llmProvider, err := llm.CreateProvider(cfg.LLM)
	if err != nil {
		// LLM provider creation failed (e.g. missing API Key on first launch)
		// Still create the agent so SaveLLMConfig can hot-reload later
		log.Warnf("LLM provider not available: %v (agent will initialize without it)", err)
		llmProvider = nil
	}

	screenshotProvider, err := screenshot.CreateProvider(cfg.Screenshot)
	if err != nil {
		log.Warnf("Failed to create screenshot provider: %v", err)
		// Screenshot is optional, continue without it
		screenshotProvider = nil
	}

	// Create tool registry
	toolRegistry, err := tool.CreateRegistry(cfg.Tool)
	if err != nil {
		log.Warnf("Failed to create tool registry: %v", err)
		toolRegistry = nil
	}

	// exit_conversation_mode 是 Conversation 生命周期的核心工具（非可选配置），
	// 确保存在并注入生命周期（详见 ensureExitConversationTool 注释）。
	// 必须在 buildSystemPromptWithTools 之前，工具定义才会进入系统提示词。
	ensureExitConversationTool(toolRegistry)

	// Inject screenshot provider into ScreenshotTool if available
	if screenshotProvider != nil && toolRegistry != nil {
		if screenshotTool, exists := toolRegistry.GetTool("capture_screenshot"); exists {
			if st, ok := screenshotTool.(*tools.ScreenshotTool); ok {
				st.SetScreenshotProvider(screenshotProvider)
			}
		}
	}
	// 所有运行时依赖注入完成后，过滤掉仍不可用的工具。
	// CreateRegistry 不再做可用性检查（避免"先过滤后注入"的顺序 bug），
	// 这里做最终过滤：没有拿到必要依赖的工具（如缺少 ScreenshotProvider 的
	// capture_screenshot）会被移除，不会出现在 LLM 的可用工具列表中。
	if toolRegistry != nil {
		if removed := toolRegistry.FilterUnavailable(); removed > 0 {
			log.Debugf("Filtered %d unavailable tool(s) after dependency injection", removed)
		}
	}

	// Build system prompt with tool definitions if tools are available
	systemPrompt := buildSystemPromptWithTools(defaultSystemPrompt, toolRegistry)

	// Create game manager（Phase 12 引入；TFT plugin 在 main.go blank import）
	gameManager, gErr := game.CreateManager(cfg.Game)
	if gErr != nil {
		log.Warnf("Failed to create game manager: %v", gErr)
		gameManager = nil
	}

	agentInstance = &Agent{
		llmProvider:        llmProvider,
		screenshotProvider:  screenshotProvider,
		toolRegistry:       toolRegistry,
		enableTools:        toolRegistry != nil && toolRegistry.Count() > 0,
		systemPrompt:       systemPrompt,
		gameManager:        gameManager,
		screenshotOnDetect: cfg.Game.ScreenshotOnDetect,
	}

	// Phase 17-A：通用插件 wiring
	//   - 每个实现 game.SetupReceiver 的插件接收 GameState / Knowledge 依赖
	//   - 每个实现 game.ToolContributor 的插件把自己的工具挂到 registry
	//   - 不再针对 "tft" / 具体插件名做特殊处理
	if gameManager != nil {
		agentInstance.wirePlugins()
	}

	// 构造 GameContextPreparer（薄包装，委托给插件的 GameContextRenderer）
	agentInstance.gameContextPreparer = NewGameContextPreparer(gameManager)

	// 创建初始对话
	agentInstance.newConversation()

	// 注册输入回调
	registerInputCallback(agentInstance)

	// Log initialization summary
	providerName := "none"
	if llmProvider != nil {
		providerName = llmProvider.Name()
	}
	if toolRegistry != nil && toolRegistry.Count() > 0 {
		log.Debugf("Agent Core initialized with LLM: %s, %d tools enabled", providerName, toolRegistry.Count())
	} else if screenshotProvider != nil && screenshotProvider.IsAvailable() {
		log.Debugf("Agent Core initialized with LLM: %s, Screenshot: %s, no tools enabled", providerName, screenshotProvider.Name())
	} else {
		log.Debugf("Agent Core initialized with provider: %s (screenshot not available, no tools enabled)", providerName)
	}
	return nil
}

// ensureExitConversationTool 确保 exit_conversation_mode 存在于 registry 并注入
// Conversation 生命周期（Voice Refactoring Phase 4）。
//
// 该工具是 Conversation 自然语言退出的核心能力，不是可选配置 —— 不走
// cfg.Tool.Enabled 过滤（既有用户的持久化列表在新工具出现前已落盘，不会包含它），
// 缺失时直接 Add 进 registry。
//
// 注入时序覆盖两条路径：
//   - Agent 先于 VoiceController 创建（main.go 启动顺序）：此处只建工具，
//     requester 由 SetVoiceController 在 VC 就绪后补注入（VC 持有 ConversationManager）
//   - Agent 重建晚于 VC（SaveLLMConfig from-scratch）：此处一并完成注入
func ensureExitConversationTool(registry *tool.ToolRegistry) {
	if registry == nil {
		return
	}

	if _, exists := registry.GetTool("exit_conversation_mode"); !exists {
		t, err := tools.NewExitConversationTool(tool.Config{})
		if err != nil {
			log.Warnf("Failed to create exit_conversation_mode tool: %v", err)
			return
		}
		registry.Add(t)
		log.Debug("Registered core tool: exit_conversation_mode")
	}

	if voiceControllerRef == nil {
		return
	}
	if t, ok := registry.GetTool("exit_conversation_mode"); ok {
		if et, ok := t.(*tools.ExitConversationTool); ok {
			et.SetConversationExitRequester(voiceControllerRef.GetConversationManager())
		}
	}
}

// registerInputCallback 将 Agent 的输入处理函数注册到 InputManager。
//
// 必须使用 SetCallback（替换语义）而非追加：SaveLLMConfig 会重建 Agent 实例，
// 若旧 Agent 的回调残留（append 语义），一条用户输入会被新旧多个 Agent 各自
// 处理一次 —— 双 LLM 调用、双 chatUserMessage、Overlay 重复显示 user 消息。
// Init 与 SaveLLMConfig 的重建路径都经由本入口，保证回调始终指向当前 Agent。
func registerInputCallback(a *Agent) {
	if m := input.Current(); m != nil {
		m.SetCallback(a.onUserInput)
	}
}

// Shutdown 关闭 Agent
func Shutdown() {
	log.Debug("Shutting down Agent Core...")
	agentInstance = nil
}

// Current 获取 Agent 实例
func Current() *Agent {
	return agentInstance
}

// IsReady 检查 Agent 是否就绪
func (a *Agent) IsReady() bool {
	return a.llmProvider != nil && a.llmProvider.IsConfigured()
}

// GetLLMProvider 获取 LLM Provider
func (a *Agent) GetLLMProvider() llm.LLMProvider {
	return a.llmProvider
}

// GetConversation 获取当前对话
func (a *Agent) GetConversation() []Message {
	a.mu.RLock()
	defer a.mu.RUnlock()

	if a.currentConv == nil {
		return nil
	}
	return a.currentConv.Messages
}

// NewConversation 开始新对话
func (a *Agent) NewConversation() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.newConversation()
}

// newConversation 创建新对话（内部，不锁）
func (a *Agent) newConversation() {
	conv := Conversation{
		ID:         "conv-" + log.RandomID(8),
		Messages:   make([]Message, 0),
	}

	// 添加系统提示
	if a.systemPrompt != "" {
		conv.Messages = append(conv.Messages, Message{
			Role:    llm.RoleSystem,
			Content: a.systemPrompt,
		})
	}

	a.conversations = append(a.conversations, conv)
	a.currentConv = &a.conversations[len(a.conversations)-1]

	log.Debugf("New conversation created: %s", a.currentConv.ID)
}

// AddUserMessage 添加用户消息
func (a *Agent) AddUserMessage(content string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.currentConv == nil {
		a.newConversation()
	}

	a.currentConv.Messages = append(a.currentConv.Messages, Message{
		Role:    llm.RoleUser,
		Content: content,
	})

	log.Debugf("Added user message: %d chars", len(content))
}

// AddAssistantMessage 添加助手消息
func (a *Agent) AddAssistantMessage(content string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.currentConv == nil {
		return
	}

	a.currentConv.Messages = append(a.currentConv.Messages, Message{
		Role:    llm.RoleAssistant,
		Content: content,
	})

	log.Debugf("Added assistant message: %d chars", len(content))
}

// Chat 发送当前对话到 LLM 并获取回复（非流式）
func (a *Agent) Chat(ctx context.Context) (string, errors.AppError) {
	a.mu.RLock()
	messages := a.convertMessages()
	a.mu.RUnlock()

	req := llm.ChatCompletionRequest{
		Messages:    messages,
		Temperature: 0.7,
		Stream:      false,
	}

	resp, err := a.llmProvider.ChatCompletion(ctx, req)
	if err != nil {
		return "", err
	}

	a.mu.Lock()
	a.currentConv.Messages = append(a.currentConv.Messages, Message{
		Role:    llm.RoleAssistant,
		Content: resp.Content,
	})
	a.mu.Unlock()

	return resp.Content, nil
}

// ChatStream 发送当前对话到 LLM 并获取流式回复
func (a *Agent) ChatStream(ctx context.Context) (<-chan llm.StreamChunk, errors.AppError) {
	a.mu.RLock()
	messages := a.convertMessages()
	a.mu.RUnlock()

	req := llm.ChatCompletionRequest{
		Messages:    messages,
		Temperature: 0.7,
		Stream:      true,
	}

	ch, err := a.llmProvider.ChatCompletionStream(ctx, req)
	if err != nil {
		return nil, err
	}

	return ch, nil
}

// chatWithOptions 发送当前对话到 LLM 并获取非流式回复，支持单次请求附加上下文
//
// Phase 18-A：恢复 GameContext → ExtraSystemPrompt 注入能力。
//   - ExtraSystemPrompt 只附加到本次请求的 system 消息副本，不写入对话历史
//   - 同一 user turn 内的工具循环多次调用都带同一份 opts（GameContext 不变）
//   - opts 为零值时等价于 Chat(ctx)
//
// 返回：content（文本回复）、toolCalls（模型请求的工具调用，可能为空）、err
func (a *Agent) chatWithOptions(ctx context.Context, opts ChatOptions) (string, []llm.ToolCall, errors.AppError) {
	a.mu.RLock()
	messages := a.convertMessages()
	a.mu.RUnlock()

	// 把 ExtraSystemPrompt 附加到 system 消息（仅本次请求）
	// 防御性：若对话中没有 system 消息但 ExtraSystemPrompt 非空，主动插入一条
	if opts.ExtraSystemPrompt != "" {
		systemIdx := -1
		for i := range messages {
			if messages[i].Role == llm.RoleSystem {
				systemIdx = i
				break
			}
		}
		if systemIdx >= 0 {
			messages[systemIdx].Content = messages[systemIdx].Content + "\n\n" + opts.ExtraSystemPrompt
		} else {
			// 没有 system 消息：在头部插入一条
			messages = append([]llm.ChatMessage{{
				Role:    llm.RoleSystem,
				Content: opts.ExtraSystemPrompt,
			}}, messages...)
		}
	}

	// 构建请求：如果 registry 有工具，传入 OpenAI function calling 原生格式
	req := llm.ChatCompletionRequest{
		Messages:    messages,
		Temperature: 0.7,
		Stream:      false,
	}
	if a.toolRegistry != nil && a.toolRegistry.Count() > 0 {
		req.Tools = a.buildToolDefs()
	}

	resp, err := a.llmProvider.ChatCompletion(ctx, req)
	if err != nil {
		return "", nil, err
	}

	// 注意：chatWithOptions 不把 assistant 回复写入对话历史。
	// 历史写入由调用方（streamFinalAnswer / ChatWithTools）负责，
	// 这样 chatStreamWithTools 的工具循环可以在"最终答案"确定时一次性写入。
	return resp.Content, resp.ToolCalls, nil
}

// buildToolDefs 把 registry 中的工具转为 OpenAI function calling 格式的 ToolDef 列表
func (a *Agent) buildToolDefs() []llm.ToolDef {
	tools := a.toolRegistry.ListTools()
	defs := make([]llm.ToolDef, 0, len(tools))
	for _, t := range tools {
		defs = append(defs, llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			Parameters:  t.InputSchema(),
		})
	}
	return defs
}

// convertMessages 转换为 LLM 请求消息格式
// Phase 17-B：透传 Images 字段（工具调用返回的截图等多模态内容）
// Phase 19-A：透传 ToolCalls / ToolCallID（OpenAI function calling 原生格式）
func (a *Agent) convertMessages() []llm.ChatMessage {
	if a.currentConv == nil {
		return nil
	}

	result := make([]llm.ChatMessage, len(a.currentConv.Messages))
	for i, msg := range a.currentConv.Messages {
		result[i] = llm.ChatMessage{
			Role:       msg.Role,
			Content:    msg.Content,
			Images:     msg.Images,       // Phase 17-B: 透传图片数据（截图等）
			ToolCalls:  msg.ToolCalls,    // Phase 19-A: assistant 工具调用请求
			ToolCallID: msg.ToolCallID,   // Phase 19-A: tool 结果消息关联
		}
	}
	return result
}

// onUserInput 处理来自输入模块的用户输入（文本 + 语音都走这里）
// Phase 18-A：恢复 prepareGameOptions 调用（Phase 17-B 重构时丢失的 GameContext 注入链路）
//   - 先调 prepareGameOptions 决定是否注入 GameContext → ExtraSystemPrompt
//   - 再进入 chatStreamWithTools 工具循环（支持 capture_screenshot 等工具调用）
func (a *Agent) onUserInput(in input.UserInput) {
	log.Debugf("Agent received user input from %s: %s", in.Source, in.Text)

	// Phase 8F：广播用户消息事件（onUserInput 是文本/语音/QuickInput 所有输入
	// 源的唯一汇聚点）。独立 Overlay webview 依赖它组装对话的 user 侧 ——
	// Main Chat 的 handleSubmit 是纯前端行为，不会产生任何事件。
	// 必须在最前面同步 emit，保证先于所有 llmChunk 到达。
	// 注意：App.vue 不监听此事件（它本地已 push user 消息），仅 Overlay webview 使用。
	emitEvent("chatUserMessage", in.Text)

	if !a.IsReady() {
		log.Error("Agent not ready: LLM provider not configured")
		emitEvent("llmChunk", "[错误] LLM 未配置，请先在设置中配置 API Key")
		emitEvent("llmFinish", nil)
		return
	}

	// Text Trigger（Voice Refactoring Phase 4）：文本输入纳入统一 Turn 生命周期 ——
	// 与 PTT 相同的 standalone Turn 语义（不创建 Conversation，完成后回 Idle）。
	// onUserInput 是 Main Chat / QuickInput 所有文本输入的唯一汇聚点
	// （均经 Bindings.ChatStream → SourceText）。语音输入（SourceVoice）的
	// 生命周期已由 VoiceController 管理，不重复接入。
	// VoiceController 不存在（无音频环境）时退化为无生命周期管理，行为与旧版一致。
	if in.Source == input.SourceText && voiceControllerRef != nil {
		voiceControllerRef.StartTextTurn()
	}

	a.AddUserMessage(in.Text)

	ctx := context.Background()

	// Phase 18-A：GameContext → ExtraSystemPrompt 注入（0 LLM 调用，纯本地）
	opts := a.prepareGameOptions(ctx, in.Text)

	// 工具循环期间用户等待；最终答案以模拟流式推送到前端
	a.chatStreamWithTools(ctx, opts)
}

// chatStreamWithTools 执行工具循环，最终答案通过事件推送到前端
// Phase 17-B 核心方法：打通 "听 → 想 → 看 → 回答 → 说" 闭环
// Phase 18-A：接受 ChatOptions，把 ExtraSystemPrompt 注入每轮 LLM 请求
// Phase 19-A：切换到 OpenAI 原生 function calling（不再解析 <|ToolCall|> 标记）
//
//	（不修改对话历史；同一 user turn 内的工具循环迭代共享同一份 opts）
//
// 流程：
//  1. 非流式 LLM 调用（带 ExtraSystemPrompt + tools）→ 检查是否需要工具
//  2. 如果需要工具 → 执行 → 把结果以 role=tool 消息加入对话 → 重复
//  3. 如果不需要工具 → 这是最终答案 → 通过事件模拟流式推送
//  4. 调用 postResponseHook（触发 TTS）
//
// Token 策略：
//   - 普通问题：1 次 LLM 调用，0 次工具调用
//   - 视觉问题：2-3 次 LLM 调用（判断+执行+最终回答），1 次截图
func (a *Agent) chatStreamWithTools(ctx context.Context, opts ChatOptions) {
	const maxToolCalls = 5

	for toolCallsMade := 0; toolCallsMade < maxToolCalls; toolCallsMade++ {
		// 每轮 LLM 调用都带上 ExtraSystemPrompt（同一 user turn 内 GameContext 不变）
		content, toolCalls, err := a.chatWithOptions(ctx, opts)
		if err != nil {
			log.Errorf("LLM call failed in tool loop: %v", err)
			emitEvent("llmChunk", "[错误] "+err.Error())
			emitEvent("llmFinish", nil)
			// 即使 fullResponse 为空也要调 hook，恢复 voiceController 状态
			if a.postResponseHook != nil {
				a.postResponseHook("")
			}
			return
		}

		if len(toolCalls) == 0 {
			// 没有工具调用 → 这是最终答案 → 模拟流式推送
			// streamFinalAnswer 内部会写入历史（AddAssistantMessage）
			a.streamFinalAnswer(content)
			return
		}

		// 中间工具调用响应写入历史，让下一轮 LLM 看到"我刚才请求了什么工具"
		// （chatWithOptions 故意不写历史，避免最终答案被 streamFinalAnswer 重复写入）
		a.addAssistantToolCallMessage(content, toolCalls)

		// 执行每个工具（带超时）
		for _, tc := range toolCalls {
			log.Debugf("Executing tool: %s (call %d/%d)", tc.Name, toolCallsMade+1, maxToolCalls)
			toolCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			result, execErr := a.executeTool(toolCtx, &ToolCall{
				ID:         tc.ID,
				Name:       tc.Name,
				Parameters: json.RawMessage(tc.Arguments),
			})
			cancel()

			if execErr != nil {
				log.Errorf("Tool %s failed: %v", tc.Name, execErr)
				// 工具失败仍把错误结果加入对话，让 LLM 知道发生了什么
			} else {
				log.Debugf("Tool %s executed successfully, result type: %v", tc.Name, result.Type)
			}

			// 把工具结果加入对话（role=tool 消息，图片结果会紧跟 user message）
			a.addToolResultToConversation(tc, result)
		}
	}

	// 达到最大工具调用次数
	log.Warnf("Max tool calls (%d) reached", maxToolCalls)
	emitEvent("llmChunk", "[已达到最大工具调用次数，停止执行]")
	emitEvent("llmFinish", nil)
	if a.postResponseHook != nil {
		a.postResponseHook("")
	}
}

// addAssistantToolCallMessage 把 assistant 的工具调用请求写入对话历史
//
// OpenAI function calling 协议要求：assistant 消息带 tool_calls 后，
// 后续必须紧跟对应的 role=tool 消息。
func (a *Agent) addAssistantToolCallMessage(content string, toolCalls []llm.ToolCall) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.currentConv == nil {
		return
	}

	// 转换为 llm.ToolCall 列表（已经是了，直接用）
	a.currentConv.Messages = append(a.currentConv.Messages, Message{
		Role:      llm.RoleAssistant,
		Content:   content,
		ToolCalls: toolCalls,
	})
}

// streamFinalAnswer 把最终答案通过事件模拟流式推送到前端
//
// 工具循环结束后调用。把完整答案按小块推送，让前端有流式显示效果，
// 同时触发 postResponseHook（TTS 播放）。
func (a *Agent) streamFinalAnswer(answer string) {
	a.AddAssistantMessage(answer)

	go func() {
		// 按小块推送，模拟流式效果（每块 5 个 rune，间隔 20ms）
		// 对于短回答（< 50 字），总耗时约 200ms，用户几乎感觉不到延迟
		// 对于长回答，有明显的逐字出现效果
		runes := []rune(answer)
		chunkSize := 5
		for i := 0; i < len(runes); i += chunkSize {
			end := i + chunkSize
			if end > len(runes) {
				end = len(runes)
			}
			emitEvent("llmChunk", string(runes[i:end]))
			time.Sleep(20 * time.Millisecond)
		}
		emitEvent("llmFinish", nil)
		log.Debugf("Agent streaming complete: %d chars", len(answer))
		// 触发 post-response hook（用于 TTS 等）
		// 即使 answer 为空也要调，否则 voiceController 状态机永远卡在 Processing
		if a.postResponseHook != nil {
			a.postResponseHook(answer)
		}
	}()
}

// SetPostResponseHook 设置响应完成钩子（流式结束后调用，传入完整文本）
func (a *Agent) SetPostResponseHook(hook PostResponseHook) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.postResponseHook = hook
}

// ClearHistory 清空对话历史
func (a *Agent) ClearHistory() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.newConversation()
	log.Debug("Conversation history cleared")
}

// CaptureScreenshot 捕获屏幕截图
func (a *Agent) CaptureScreenshot(ctx context.Context, req screenshot.ScreenshotRequest) (*screenshot.Screenshot, errors.AppError) {
	if a.screenshotProvider == nil || !a.screenshotProvider.IsAvailable() {
		return nil, errors.New(errors.CodeScreenshotFailed, "screenshot provider not available")
	}
	return a.screenshotProvider.Capture(ctx, req)
}

// GetScreenshotProvider 获取截图 Provider
func (a *Agent) GetScreenshotProvider() screenshot.ScreenshotProvider {
	return a.screenshotProvider
}

// IsScreenshotAvailable 检查截图是否可用
func (a *Agent) IsScreenshotAvailable() bool {
	return a.screenshotProvider != nil && a.screenshotProvider.IsAvailable()
}

// GetGameManager 返回 game.Manager（Phase 12）
func (a *Agent) GetGameManager() *game.Manager {
	return a.gameManager
}

// GetGameContext 返回最近一次 ContextProvider 写入的 GameContext（Phase 16-B）
//
// 不触发检测；只读快照。Phase 12 起 game.ContextProvider 负责填充。
func (a *Agent) GetGameContext() *game.GameContext {
	if a.gameManager == nil {
		return nil
	}
	return a.gameManager.LastKnown()
}

// GetKnowledgeProvider 返回当前注入的 KnowledgeProvider（Phase 16-A+）
//
// Phase 17-A：返回类型改为 any。调用方需要 type-assert 到具体接口。
// 实际对象通常是 *knowledge.Service（实现 game.KnowledgeProvider + 5 个 Get*）。
func (a *Agent) GetKnowledgeProvider() any {
	return a.knowledgeProvider
}

// SetKnowledgeProvider 注入 KnowledgeProvider（main.go 启动 KB 服务后调用）
//
// Phase 17-A：
//   - 类型改为 any（Agent Core 不再 import 任何具体 KB 接口）
//   - 重新调用 wirePlugins，把 KB 转发到实现 game.SetupReceiver 的插件
//     （插件内部自行 type-assert 到自己需要的接口）
//   - 不再调 rebuildPreparer（Preparer 不再持有 KB / grounder / analyzers）
func (a *Agent) SetKnowledgeProvider(kb any) {
	a.knowledgeProvider = kb
	if a.gameManager != nil {
		a.wirePlugins()
	}
}

// wirePlugins 通用插件协作入口（Phase 17-A）
//
// 两步：
//  1. 对每个实现 game.SetupReceiver 的插件注入 GameState + Knowledge 依赖
//  2. 对每个实现 game.ToolContributor 的插件调用 RegisterTools
//
// 不感知具体插件类型 / 工具名。Agent Core 不再 import internal/game/plugins/*。
//
// 幂等：重复调用安全（SetupReceiver 内部覆盖，ToolContributor 内部覆盖）。
// 何时调用：
//   - Init 后（首次建立 gameManager 时）
//   - SetKnowledgeProvider 后（KB 注入时，让插件刷新 KB 引用）
func (a *Agent) wirePlugins() {
	if a.gameManager == nil {
		return
	}
	plugins := a.gameManager.Plugins()
	if len(plugins) == 0 {
		return
	}

	// 1) SetupReceiver：把 GameState / Knowledge 注入插件
	setupDeps := game.SetupDeps{
		GameState: managerSnapshotProvider{manager: a.gameManager},
		Knowledge: a.knowledgeProvider,
	}
	for _, pl := range plugins {
		if sr, ok := pl.(game.SetupReceiver); ok {
			if err := sr.AttachDependencies(setupDeps); err != nil {
				log.Warnf("agent: plugin %s AttachDependencies failed: %v", pl.ID(), err)
				continue
			}
			log.Debugf("agent: plugin %s attached deps (state+k)", pl.ID())
		}
	}

	// 2) ToolContributor：让插件把自己的工具挂到 registry
	if a.toolRegistry != nil {
		for _, pl := range plugins {
			if tc, ok := pl.(game.ToolContributor); ok {
				if err := tc.RegisterTools(a.toolRegistry); err != nil {
					log.Warnf("agent: plugin %s RegisterTools failed: %v", pl.ID(), err)
					continue
				}
				log.Debugf("agent: plugin %s registered tools", pl.ID())
			}
		}
	}
}

// managerSnapshotProvider 把 *game.Manager 适配为 game.GameStateProvider
//
// Phase 17-A：原本在 internal/agent/tft_tools_wiring.go（已删除）。
// 这是 Agent Core 内的通用工具，类型只依赖 game 包，零游戏特定。
type managerSnapshotProvider struct {
	manager *game.Manager
}

// Snapshot 委托给 manager（manager 为 nil 时返回 nil）
func (p managerSnapshotProvider) Snapshot() *game.GameContext {
	if p.manager == nil {
		return nil
	}
	return p.manager.Snapshot()
}

// prepareGameOptions 根据当前游戏上下文与用户输入，构建单次 LLM 请求的附加选项
//
// Phase 18-A 修复：Phase 17-B 重构时 onUserInput 与 chatStreamWithTools 之间丢失了
// GameContext 注入链路，导致 TFT PromptRenderer 永远不会被调用。
//
// 现在：
//   - 委托 gameContextPreparer.Prepare 决定是否注入
//   - Preparer 内部委托给实现 game.GameContextRenderer 的插件（如 tft）
//   - 0 LLM 调用：所有分析（grounder/composition/economy/equipment/preparation）都是本地确定性计算
//
// Token 策略：
//   - 非游戏问题 → 插件返回 used=false → 0 额外 token
//   - 游戏相关问题 → 插件返回紧凑 Markdown（<=3000 token）注入到 ExtraSystemPrompt
func (a *Agent) prepareGameOptions(ctx context.Context, userInput string) ChatOptions {
	if a.gameContextPreparer == nil {
		return ChatOptions{}
	}

	summary, _, used := a.gameContextPreparer.Prepare(ctx, userInput)
	if !used || summary == "" {
		return ChatOptions{}
	}

	return ChatOptions{ExtraSystemPrompt: summary}
}

// ToolCall 工具调用请求（OpenAI function calling 原生格式）
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Parameters json.RawMessage `json:"parameters"`
}

// buildSystemPromptWithTools 构建包含工具使用指导的系统提示词
// Phase 19-A：原生 function calling 下，工具定义已通过 API tools 参数传递，
// system prompt 只保留截图使用时机等语义指导（模型需要知道"为什么"要截图）
func buildSystemPromptWithTools(basePrompt string, registry *tool.ToolRegistry) string {
	if registry == nil || registry.Count() == 0 {
		return basePrompt
	}

	// 检查是否有截图工具
	hasScreenshot := false
	for _, t := range registry.ListTools() {
		if t.Name() == "capture_screenshot" {
			hasScreenshot = true
			break
		}
	}

	if !hasScreenshot {
		return basePrompt
	}

	// 只保留截图使用时机指导（不重复工具定义，避免浪费 token）
	screenshotGuidance := `

**关于 capture_screenshot 工具**：
- 当用户询问"看看屏幕"、"帮我看看"、"看看现在"等视觉相关问题时调用
- 当用户问"现在应该怎么做"、"接下来怎么走"、"这个界面什么意思"等需要看到画面的问题时调用
- 当用户描述当前游戏/应用界面并询问含义时调用
- 普通聊天（"你好"、"你是谁"、"谢谢"）不需要调用
- 不涉及当前画面的抽象问题或知识问答不需要调用
- 已经看过当前画面且用户没有要求重新查看的追问不需要调用
`

	return basePrompt + screenshotGuidance
}

// ChatWithTools 执行 Agent Loop 处理工具调用（非流式路径）
// 流程: 用户提问 → LLM 判断是否需要工具 → 执行工具 → 结果加入上下文 → LLM 回答
//
// Phase 19-A：切换到 OpenAI function calling 原生格式（不再解析 <|ToolCall|> 标记）
func (a *Agent) ChatWithTools(ctx context.Context) (string, errors.AppError) {
	maxToolCalls := 5 // 防止无限循环
	toolCallsMade := 0

	for {
		if toolCallsMade >= maxToolCalls {
			err := errors.New(errors.CodeLLMResponse, "too many tool calls (max 5), stopping")
			return "", err
		}

		// Get response from LLM（带 tools 参数）
		content, toolCalls, err := a.chatWithOptions(ctx, ChatOptions{})
		if err != nil {
			return "", err
		}

		// No tool call, return final answer
		if len(toolCalls) == 0 {
			return content, nil
		}

		// 写入 assistant tool_calls 消息
		a.addAssistantToolCallMessage(content, toolCalls)

		for _, tc := range toolCalls {
			toolCallsMade++
			log.Debugf("LLM requested tool call: %s", tc.Name)

			// Execute tool with timeout
			toolCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			result, execErr := a.executeTool(toolCtx, &ToolCall{
				ID:         tc.ID,
				Name:       tc.Name,
				Parameters: json.RawMessage(tc.Arguments),
			})
			cancel()

			if execErr != nil {
				log.Errorf("Tool execution failed: %v", execErr)
			} else {
				log.Debugf("Tool %s executed successfully, result type: %v", tc.Name, result.Type)
			}

			// Add tool result to conversation
			a.addToolResultToConversation(tc, result)
		}

		// Loop back to send augmented context to LLM
	}
}

// executeTool 执行单个工具调用
func (a *Agent) executeTool(ctx context.Context, call *ToolCall) (*tool.ToolResult, errors.AppError) {
	t, exists := a.toolRegistry.GetTool(call.Name)
	if !exists {
		err := errors.New(errors.CodeInvalidConfig, "tool not found: "+call.Name)
		return &tool.ToolResult{
			Success: false,
			Error:   err.Message(),
		}, err
	}

	return t.Execute(ctx, call.Parameters)
}

// addToolResultToConversation 将工具结果添加到对话
// Phase 19-A：切换到 OpenAI function calling 原生格式
//   - 文本/JSON 结果 → role=tool 消息（带 tool_call_id）
//   - 图片结果 → role=tool 消息（文本说明）+ user message with Images（多模态）
//
// OpenAI 协议要求：assistant 带 tool_calls 的消息后，必须紧跟对应的 role=tool 消息。
func (a *Agent) addToolResultToConversation(tc llm.ToolCall, result *tool.ToolResult) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.currentConv == nil {
		return
	}

	// 防御：result 为 nil 时返回错误文本
	if result == nil {
		result = &tool.ToolResult{
			Type:    tool.ToolResultTypeText,
			Text:    "Tool returned nil result",
			Success: false,
			Error:   "nil result",
		}
	}

	// 图片结果：先写 role=tool 消息（告知 tool 完成），再写 user message with Images
	if result.Type == tool.ToolResultTypeImage && result.Image != "" {
		// 第一条：tool 结果消息（纯文本）
		a.currentConv.Messages = append(a.currentConv.Messages, Message{
			Role:       llm.RoleTool,
			Content:    "Screenshot captured. Image is attached in the following message.",
			ToolCallID: tc.ID,
		})
		// 第二条：user message with 图片（多模态）
		a.currentConv.Messages = append(a.currentConv.Messages, Message{
			Role:    llm.RoleUser,
			Content: "[Screenshot from capture_screenshot tool]",
			Images: []llm.ImageContent{
				{DataURI: result.Image, MIMEType: "image/jpeg"},
			},
			ScreenshotAttached: true,
		})
		return
	}

	// 文本/JSON 结果：role=tool 消息
	content := result.Text
	if !result.Success {
		content = "Error: " + result.Error
	} else if result.Data != nil {
		// JSON 结构化数据：直接序列化
		content = string(result.Data)
	}

	a.currentConv.Messages = append(a.currentConv.Messages, Message{
		Role:       llm.RoleTool,
		Content:    content,
		ToolCallID: tc.ID,
	})
}

// 默认系统提示词
const defaultSystemPrompt = `你是 Aurora，一个专业的 PC 游戏 AI 助手。
你帮助玩家解答游戏相关问题，提供游戏策略、装备搭配、任务攻略等建议。

请遵守以下规则：
1. 回答简洁明了，重点突出
2. 如果不知道答案，直接说不知道，不要编造
3. 只提供游戏攻略和知识，不提供作弊方法
4. 保持友好专业的语气
`;
