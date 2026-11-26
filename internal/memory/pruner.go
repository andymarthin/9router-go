package memory

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// DefaultStaleToolOutputChars is the character threshold above which stale
	// tool outputs outside the kept recent window are collapsed in-place when
	// PruneOptions.MaxToolOutputChars is unset (<= 0).
	DefaultStaleToolOutputChars = 500

	// DefaultMaxTrackedSessions bounds the in-memory SessionTracker map so
	// long-running daemons never accumulate unbounded per-session state.
	DefaultMaxTrackedSessions = 1024

	// DefaultMaxTrackedFilesPerSession bounds tracked tool/file entries per session.
	DefaultMaxTrackedFilesPerSession = 512

	prunedToolOutputPrefix = "[pruned tool output:"
	maxSummaryTargetChars  = 80
)

// toolActionKind classifies tool invocations for redundant re-fetch tracking.
type toolActionKind uint8

const (
	toolActionOther toolActionKind = iota
	toolActionRead
	toolActionWrite
	toolActionShell
)

// toolOutputStatus records the normalized status token rendered inside a pruned
// tool output summary line.
type toolOutputStatus string

const (
	toolStatusOK    toolOutputStatus = "ok"
	toolStatusError toolOutputStatus = "error"
)

type toolPathKey struct {
	tool string
	path string
}

type prunedFileRecord struct {
	originCallID string
	originMsgIdx int
}

type sessionFileState struct {
	pruned           map[toolPathKey]prunedFileRecord
	countedRefetches map[string]struct{}
}

// SessionTracker tracks pruned file-read tool outputs per session in a
// goroutine-safe, memory-bounded structure to detect redundant file re-fetches
// across both single-request and multi-request sessions.
type SessionTracker struct {
	mu                 sync.RWMutex
	maxSessions        int
	maxFilesPerSession int
	sessions           map[string]*sessionFileState
	order              []string
}

// NewSessionTracker returns a SessionTracker configured with default bounds.
func NewSessionTracker() *SessionTracker {
	return NewSessionTrackerWithLimits(DefaultMaxTrackedSessions, DefaultMaxTrackedFilesPerSession)
}

// NewSessionTrackerWithLimits returns a SessionTracker with explicit session
// and per-session file caps. Non-positive values fall back to defaults.
func NewSessionTrackerWithLimits(maxSessions, maxFilesPerSession int) *SessionTracker {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxTrackedSessions
	}
	if maxFilesPerSession <= 0 {
		maxFilesPerSession = DefaultMaxTrackedFilesPerSession
	}
	return &SessionTracker{
		maxSessions:        maxSessions,
		maxFilesPerSession: maxFilesPerSession,
		sessions:           make(map[string]*sessionFileState),
		order:              make([]string, 0, minInt(maxSessions, 64)),
	}
}

// Len returns the number of sessions currently tracked.
func (t *SessionTracker) Len() int {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.sessions)
}

// ResetSession removes all tracked state for sessionID.
func (t *SessionTracker) ResetSession(sessionID string) {
	if t == nil || sessionID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.sessions[sessionID]; !ok {
		return
	}
	delete(t.sessions, sessionID)
	for i, id := range t.order {
		if id == sessionID {
			t.order = append(t.order[:i], t.order[i+1:]...)
			break
		}
	}
}

// RecordPruned marks (toolName, targetPath) as having had its tool output
// pruned in sessionID.
func (t *SessionTracker) RecordPruned(sessionID, toolName, targetPath, toolCallID string) {
	if t == nil || sessionID == "" {
		return
	}
	normTool := normalizeToolName(toolName)
	normPath := normalizeFilePath(targetPath)
	if normTool == "" || normPath == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.getOrCreateSessionLocked(sessionID)
	t.recordPrunedLocked(st, toolPathKey{tool: normTool, path: normPath}, toolCallID)
}

// RecordWrite clears all pruned-read markers targeting targetPath in sessionID
// because the file has been modified since its previous read was pruned.
func (t *SessionTracker) RecordWrite(sessionID, targetPath string) {
	if t == nil || sessionID == "" {
		return
	}
	normPath := normalizeFilePath(targetPath)
	if normPath == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st, ok := t.sessions[sessionID]
	if !ok {
		return
	}
	for k := range st.pruned {
		if k.path == normPath {
			delete(st.pruned, k)
		}
	}
}

// IsPruned reports whether (toolName, targetPath) is currently recorded as
// pruned without an intervening write in sessionID.
func (t *SessionTracker) IsPruned(sessionID, toolName, targetPath string) bool {
	if t == nil || sessionID == "" {
		return false
	}
	normTool := normalizeToolName(toolName)
	normPath := normalizeFilePath(targetPath)
	if normTool == "" || normPath == "" {
		return false
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	st, ok := t.sessions[sessionID]
	if !ok {
		return false
	}
	_, exists := st.pruned[toolPathKey{tool: normTool, path: normPath}]
	return exists
}

func (t *SessionTracker) snapshotSession(sessionID string) (map[toolPathKey]prunedFileRecord, map[string]struct{}) {
	pruned := make(map[toolPathKey]prunedFileRecord)
	counted := make(map[string]struct{})
	if t == nil || sessionID == "" {
		return pruned, counted
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	st, ok := t.sessions[sessionID]
	if !ok {
		return pruned, counted
	}
	for k, v := range st.pruned {
		pruned[k] = prunedFileRecord{
			originCallID: v.originCallID,
			originMsgIdx: -1,
		}
	}
	for id := range st.countedRefetches {
		counted[id] = struct{}{}
	}
	return pruned, counted
}

func (t *SessionTracker) commitSession(
	sessionID string,
	pruned map[toolPathKey]prunedFileRecord,
	newCounted []string,
) {
	if t == nil || sessionID == "" {
		return
	}
	if len(pruned) == 0 && len(newCounted) == 0 {
		t.mu.Lock()
		if st, ok := t.sessions[sessionID]; ok {
			clear(st.pruned)
		}
		t.mu.Unlock()
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.getOrCreateSessionLocked(sessionID)
	clear(st.pruned)
	for k, v := range pruned {
		t.recordPrunedLocked(st, k, v.originCallID)
	}
	for _, id := range newCounted {
		if id == "" {
			continue
		}
		if len(st.countedRefetches) >= t.maxFilesPerSession*2 {
			clear(st.countedRefetches)
		}
		st.countedRefetches[id] = struct{}{}
	}
}

func (t *SessionTracker) getOrCreateSessionLocked(sessionID string) *sessionFileState {
	if st, ok := t.sessions[sessionID]; ok {
		return st
	}
	for len(t.sessions) >= t.maxSessions && len(t.order) > 0 {
		evictID := t.order[0]
		t.order = t.order[1:]
		delete(t.sessions, evictID)
	}
	st := &sessionFileState{
		pruned:           make(map[toolPathKey]prunedFileRecord),
		countedRefetches: make(map[string]struct{}),
	}
	t.sessions[sessionID] = st
	t.order = append(t.order, sessionID)
	return st
}

func (t *SessionTracker) recordPrunedLocked(st *sessionFileState, key toolPathKey, callID string) {
	if _, exists := st.pruned[key]; !exists && len(st.pruned) >= t.maxFilesPerSession {
		// Evict one arbitrary existing entry to stay strictly bounded.
		for k := range st.pruned {
			delete(st.pruned, k)
			break
		}
	}
	st.pruned[key] = prunedFileRecord{
		originCallID: callID,
		originMsgIdx: -1,
	}
}

// FindKeepRecentStart returns the index where the kept recent conversation
// window begins for keepRecentTurns turns, always snapped backward to a clean
// human user message boundary (never a tool message or Anthropic tool_result
// user wrapper) and never separating an assistant tool call from its tool
// result.
func FindKeepRecentStart(msgs []NormalizedMessage, keepRecentTurns int) int {
	if len(msgs) == 0 {
		return 0
	}
	if keepRecentTurns <= 0 {
		keepRecentTurns = DefaultKeepRecentTurns
	}

	prefixEnd := leadingSystemPrefixEnd(msgs)
	if prefixEnd >= len(msgs) {
		return len(msgs)
	}

	// Collect indices of all clean human user messages after the system prefix.
	cleanUsers := make([]int, 0, 16)
	for i := prefixEnd; i < len(msgs); i++ {
		if isCleanUserMessage(msgs[i]) {
			cleanUsers = append(cleanUsers, i)
		}
	}

	var splitIdx int
	if len(cleanUsers) <= keepRecentTurns {
		splitIdx = prefixEnd
	} else {
		splitIdx = cleanUsers[len(cleanUsers)-keepRecentTurns]
	}

	// Guarantee tool-call / tool-result pairing integrity across splitIdx:
	// no tool or tool_result inside [splitIdx, len) may reference an assistant
	// tool_call strictly before splitIdx.
	callOwnerIdx := make(map[string]int)
	for i := prefixEnd; i < len(msgs); i++ {
		if msgs[i].Role != RoleAssistant {
			continue
		}
		for _, tc := range collectMessageToolCalls(msgs[i]) {
			if tc.ID != "" {
				callOwnerIdx[tc.ID] = i
			}
		}
	}

	for splitIdx > prefixEnd {
		earliestOwner := splitIdx
		for i := splitIdx; i < len(msgs); i++ {
			for _, id := range collectResultToolCallIDs(msgs[i]) {
				if owner, ok := callOwnerIdx[id]; ok && owner < earliestOwner {
					earliestOwner = owner
				}
			}
		}
		if earliestOwner >= splitIdx {
			break
		}
		splitIdx = snapBackwardToCleanUser(msgs, earliestOwner, prefixEnd)
	}

	return snapBackwardToCleanUser(msgs, splitIdx, prefixEnd)
}

// PruneMessages performs prefix-cache-safe deterministic pruning of stale
// oversized tool outputs outside the kept recent window. It never mutates the
// caller's input slice and preserves all assistant tool calls and tool result
// pairing intact.
func PruneMessages(
	sessionID string,
	msgs []NormalizedMessage,
	opts PruneOptions,
	tracker *SessionTracker,
) PruneResult {
	out := cloneMessages(msgs)
	rawTokens := EstimateMessagesTokens(out)

	result := PruneResult{
		Messages:             out,
		Modified:             false,
		RawInputTokens:       rawTokens,
		ForwardedInputTokens: rawTokens,
	}
	if len(out) == 0 {
		return result
	}

	threshold := opts.CompactionThreshold
	if threshold <= 0 {
		threshold = DefaultCompactionThreshold
	}
	keepRecentTurns := opts.KeepRecentTurns
	if keepRecentTurns <= 0 {
		keepRecentTurns = DefaultKeepRecentTurns
	}
	maxToolChars := opts.MaxToolOutputChars
	if maxToolChars <= 0 {
		maxToolChars = DefaultStaleToolOutputChars
	}

	toolCallByID := buildToolCallIndex(out)
	prunedToolIDs := make(map[string]struct{})

	// Prefix stability below threshold: do NOT mutate messages when under the
	// compaction threshold so upstream prompt prefix caches remain warm. Still
	// scan for redundant re-fetches against prior session state in tracker.
	if rawTokens >= threshold {
		prefixEnd := leadingSystemPrefixEnd(out)
		keepRecentStart := FindKeepRecentStart(out, keepRecentTurns)

		if keepRecentStart > prefixEnd {
			compactedTurnIndices := make(map[int]struct{})
			currentTurnIdx := prefixEnd

			for i := prefixEnd; i < keepRecentStart; i++ {
				if isCleanUserMessage(out[i]) {
					currentTurnIdx = i
				}

				switch out[i].Role {
				case RoleTool:
					if collapsed, callID := collapseOpenAIToolMessage(&out[i], maxToolChars, toolCallByID); collapsed {
						result.PrunedToolOutputs++
						compactedTurnIndices[currentTurnIdx] = struct{}{}
						if callID != "" {
							prunedToolIDs[callID] = struct{}{}
						}
					}
				case RoleUser:
					if count, ids := collapseAnthropicToolResults(&out[i], maxToolChars, toolCallByID); count > 0 {
						result.PrunedToolOutputs += count
						compactedTurnIndices[currentTurnIdx] = struct{}{}
						for _, id := range ids {
							if id != "" {
								prunedToolIDs[id] = struct{}{}
							}
						}
					}
				}
			}

			if result.PrunedToolOutputs > 0 {
				result.Modified = true
				result.CompactedTurns = len(compactedTurnIndices)
				result.ForwardedInputTokens = EstimateMessagesTokens(out)
			}
		}
	}

	result.RedundantRefetchCount = scanRedundantRefetches(
		sessionID,
		out,
		toolCallByID,
		prunedToolIDs,
		tracker,
	)

	return result
}

// InjectMemories injects retrieved pinned/global memories into the static
// system prefix and dynamic episodic memories at the conversation tail
// (prepended to the latest clean user message) so all preceding tokens stay
// byte-identical for upstream prompt prefix caching.
//
// Input messages are deep-cloned and never mutated in-place.
func InjectMemories(
	msgs []NormalizedMessage,
	mems *RetrievedMemories,
	keepRecentStart int,
	maxInjectedTokens int,
) ([]NormalizedMessage, []string, int) {
	out := cloneMessages(msgs)
	if mems == nil {
		return out, nil, 0
	}

	budget := maxInjectedTokens
	if budget <= 0 {
		budget = DefaultMaxInjectedTokens
	}

	if keepRecentStart < 0 {
		keepRecentStart = 0
	}
	if keepRecentStart > len(out) {
		keepRecentStart = len(out)
	}

	recentCorpus := buildRecentCorpus(out[keepRecentStart:])

	usedTokens := 0
	seenIDs := make(map[string]struct{})
	seenContent := make(map[string]struct{})
	injectedIDs := make([]string, 0, len(mems.Pinned)+len(mems.Global)+len(mems.Episodic))

	selectRecords := func(candidates []MemoryRecord) []MemoryRecord {
		selected := make([]MemoryRecord, 0, len(candidates))
		for _, rec := range candidates {
			content := strings.TrimSpace(rec.Content)
			if content == "" {
				continue
			}
			if rec.ID != "" {
				if _, dup := seenIDs[rec.ID]; dup {
					continue
				}
			}
			norm := normalizeForDedup(content)
			if norm == "" {
				continue
			}
			if _, dup := seenContent[norm]; dup {
				continue
			}
			if isMemoryInCorpus(norm, recentCorpus) {
				continue
			}

			cost := recordTokenCost(rec, content)
			if usedTokens+cost > budget {
				continue
			}

			usedTokens += cost
			if rec.ID != "" {
				seenIDs[rec.ID] = struct{}{}
				injectedIDs = append(injectedIDs, rec.ID)
			}
			seenContent[norm] = struct{}{}
			rec.Content = content
			selected = append(selected, rec)
		}
		return selected
	}

	pinnedSelected := selectRecords(mems.Pinned)
	globalSelected := selectRecords(mems.Global)

	// Locate the tail user message target BEFORE selecting episodic memories so
	// we only count episodic IDs/tokens if a user message exists to carry them.
	// (Prepending a system message shifts indices by +1, handled below.)
	hasUserTarget := findEpisodicTargetIndex(out) >= 0

	var episodicSelected []MemoryRecord
	if hasUserTarget {
		episodicSelected = selectRecords(mems.Episodic)
	}

	// 1. Inject static pinned/global memories into the system prefix.
	staticBlock := formatStaticMemoryBlock(pinnedSelected, globalSelected)
	if staticBlock != "" {
		sysIdx := -1
		for i := range out {
			if isSystemLikeRole(out[i].Role) {
				sysIdx = i
				break
			}
		}
		if sysIdx >= 0 {
			appendTextToMessage(&out[sysIdx], "\n\n"+staticBlock)
			out[sysIdx].Modified = true
		} else {
			sysMsg := NormalizedMessage{
				Role:     RoleSystem,
				Content:  staticBlock,
				Modified: true,
			}
			out = append([]NormalizedMessage{sysMsg}, out...)
		}
	}

	// 2. Inject dynamic episodic memories at the tail (latest clean user message).
	if len(episodicSelected) > 0 {
		episodicBlock := formatMemoryBlock("episodic", episodicSelected)
		targetIdx := findEpisodicTargetIndex(out)
		if targetIdx >= 0 {
			prependTextToUserMessage(&out[targetIdx], episodicBlock+"\n\n")
			out[targetIdx].Modified = true
		}
	}

	return out, injectedIDs, usedTokens
}

func leadingSystemPrefixEnd(msgs []NormalizedMessage) int {
	i := 0
	for i < len(msgs) && isSystemLikeRole(msgs[i].Role) {
		i++
	}
	return i
}

func isSystemLikeRole(role MessageRole) bool {
	return role == RoleSystem || role == RoleDeveloper
}

func isToolResultUserMessage(m NormalizedMessage) bool {
	if m.Role != RoleUser {
		return false
	}
	if m.ToolCallID != "" {
		return true
	}
	for i := range m.Parts {
		if m.Parts[i].Type == "tool_result" {
			return true
		}
	}
	return false
}

func isCleanUserMessage(m NormalizedMessage) bool {
	return m.Role == RoleUser && !isToolResultUserMessage(m)
}

func snapBackwardToCleanUser(msgs []NormalizedMessage, idx, prefixEnd int) int {
	if idx <= prefixEnd {
		return prefixEnd
	}
	if idx >= len(msgs) {
		idx = len(msgs) - 1
	}
	for idx > prefixEnd {
		if isCleanUserMessage(msgs[idx]) {
			return idx
		}
		idx--
	}
	return prefixEnd
}

func collectMessageToolCalls(m NormalizedMessage) []ToolCallRef {
	if len(m.ToolCalls) == 0 && len(m.Parts) == 0 {
		return nil
	}
	seenIdx := make(map[string]int, len(m.ToolCalls)+len(m.Parts))
	calls := make([]ToolCallRef, 0, len(m.ToolCalls)+2)

	for _, tc := range m.ToolCalls {
		enriched := enrichToolCallRef(tc)
		if enriched.ID != "" {
			seenIdx[enriched.ID] = len(calls)
		}
		calls = append(calls, enriched)
	}

	for _, p := range m.Parts {
		if p.Type != "tool_use" {
			continue
		}
		if p.ID != "" {
			if idx, ok := seenIdx[p.ID]; ok {
				if calls[idx].TargetPath == "" && calls[idx].Command == "" && len(p.Input) > 0 {
					calls[idx].Arguments = string(p.Input)
					calls[idx] = enrichToolCallRef(calls[idx])
				}
				continue
			}
			seenIdx[p.ID] = len(calls)
		}
		tc := enrichToolCallRef(ToolCallRef{
			ID:        p.ID,
			Type:      "tool_use",
			Name:      p.Name,
			Arguments: string(p.Input),
		})
		calls = append(calls, tc)
	}
	return calls
}

func collectResultToolCallIDs(m NormalizedMessage) []string {
	var ids []string
	if m.ToolCallID != "" {
		ids = append(ids, m.ToolCallID)
	}
	for i := range m.Parts {
		if m.Parts[i].Type == "tool_result" && m.Parts[i].ToolUseID != "" {
			if m.Parts[i].ToolUseID != m.ToolCallID {
				ids = append(ids, m.Parts[i].ToolUseID)
			}
		}
	}
	return ids
}

func buildToolCallIndex(msgs []NormalizedMessage) map[string]ToolCallRef {
	index := make(map[string]ToolCallRef)
	for i := range msgs {
		if msgs[i].Role != RoleAssistant {
			continue
		}
		for _, tc := range collectMessageToolCalls(msgs[i]) {
			if tc.ID != "" {
				index[tc.ID] = tc
			}
		}
	}
	return index
}

func enrichToolCallRef(tc ToolCallRef) ToolCallRef {
	if (tc.TargetPath != "" && tc.Command != "") || strings.TrimSpace(tc.Arguments) == "" {
		if tc.TargetPath != "" {
			tc.TargetPath = normalizeFilePath(tc.TargetPath)
		}
		return tc
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		return tc
	}
	if tc.TargetPath == "" {
		for _, key := range []string{
			"file_path", "filepath", "filePath", "path", "Path", "FilePath",
			"target_file", "targetFile", "target_path", "targetPath",
			"absolute_path", "AbsolutePath", "file", "filename", "uri", "document_path",
		} {
			if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
				tc.TargetPath = normalizeFilePath(v)
				break
			}
		}
	} else {
		tc.TargetPath = normalizeFilePath(tc.TargetPath)
	}
	if tc.Command == "" {
		for _, key := range []string{
			"command", "cmd", "CommandLine", "command_line", "script",
		} {
			if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
				tc.Command = strings.TrimSpace(v)
				break
			}
		}
	}
	return tc
}

func collapseOpenAIToolMessage(
	m *NormalizedMessage,
	maxToolChars int,
	toolCallByID map[string]ToolCallRef,
) (bool, string) {
	if m.HasParts && len(m.Parts) > 0 {
		combined := flattenPartsText(m.Parts)
		if strings.HasPrefix(strings.TrimSpace(combined), prunedToolOutputPrefix) {
			return false, m.ToolCallID
		}
		if len(combined) <= maxToolChars {
			return false, m.ToolCallID
		}
		ref := toolCallByID[m.ToolCallID]
		toolName := resolveToolName(m.ToolName, ref.Name, m.Name)
		target := resolveToolTarget(ref)
		status := inferToolStatus(combined, false)
		summary := formatPrunedToolOutput(toolName, target, status, len(combined))

		m.Parts = []ContentPart{{
			Type:     "text",
			Text:     summary,
			Modified: true,
		}}
		m.Content = summary
		m.Modified = true
		return true, m.ToolCallID
	}

	if strings.HasPrefix(strings.TrimSpace(m.Content), prunedToolOutputPrefix) {
		return false, m.ToolCallID
	}
	if len(m.Content) <= maxToolChars {
		return false, m.ToolCallID
	}

	ref := toolCallByID[m.ToolCallID]
	toolName := resolveToolName(m.ToolName, ref.Name, m.Name)
	target := resolveToolTarget(ref)
	status := inferToolStatus(m.Content, false)
	summary := formatPrunedToolOutput(toolName, target, status, len(m.Content))

	m.Content = summary
	m.Modified = true
	return true, m.ToolCallID
}

func collapseAnthropicToolResults(
	m *NormalizedMessage,
	maxToolChars int,
	toolCallByID map[string]ToolCallRef,
) (int, []string) {
	if len(m.Parts) == 0 {
		return 0, nil
	}
	prunedCount := 0
	var prunedIDs []string

	for j := range m.Parts {
		p := &m.Parts[j]
		if p.Type != "tool_result" {
			continue
		}
		text, origBytes := extractToolResultContent(p.Content)
		if strings.HasPrefix(strings.TrimSpace(text), prunedToolOutputPrefix) {
			continue
		}
		if origBytes <= maxToolChars {
			continue
		}

		callID := p.ToolUseID
		if callID == "" {
			callID = m.ToolCallID
		}
		ref := toolCallByID[callID]
		toolName := resolveToolName(m.ToolName, ref.Name, m.Name)
		target := resolveToolTarget(ref)
		status := inferToolStatus(text, p.IsError)
		summary := formatPrunedToolOutput(toolName, target, status, origBytes)

		encoded, err := json.Marshal(summary)
		if err != nil {
			continue
		}
		p.Content = encoded
		p.Modified = true
		m.Modified = true
		prunedCount++
		prunedIDs = append(prunedIDs, callID)
	}
	return prunedCount, prunedIDs
}

func extractToolResultContent(raw json.RawMessage) (string, int) {
	if len(raw) == 0 {
		return "", 0
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return asString, len(asString)
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err == nil && len(blocks) > 0 {
		var b strings.Builder
		for _, blk := range blocks {
			if blk.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(blk.Text)
			}
		}
		if b.Len() > 0 {
			return b.String(), len(raw)
		}
	}
	return string(raw), len(raw)
}

func resolveToolName(primary, fromCall, fallback string) string {
	for _, candidate := range []string{primary, fromCall, fallback} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed
		}
	}
	return "unknown"
}

func resolveToolTarget(ref ToolCallRef) string {
	if ref.TargetPath != "" {
		return sanitizeSingleLine(ref.TargetPath, maxSummaryTargetChars)
	}
	if ref.Command != "" {
		return sanitizeSingleLine(ref.Command, maxSummaryTargetChars)
	}
	return "-"
}

func sanitizeSingleLine(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if maxLen > 3 && len(s) > maxLen {
		return s[:maxLen-3] + "..."
	}
	if s == "" {
		return "-"
	}
	return s
}

func inferToolStatus(content string, isErrorFlag bool) toolOutputStatus {
	if isErrorFlag {
		return toolStatusError
	}
	sample := content
	if len(sample) > 512 {
		sample = sample[:512]
	}
	lower := strings.ToLower(strings.TrimSpace(sample))
	switch {
	case strings.HasPrefix(lower, "error:"),
		strings.HasPrefix(lower, "error "),
		strings.HasPrefix(lower, "failed:"),
		strings.HasPrefix(lower, "panic:"),
		strings.HasPrefix(lower, "traceback (most recent"),
		strings.Contains(lower, "exit status "),
		strings.Contains(lower, "exit code "),
		strings.Contains(lower, "\"error\":"):
		return toolStatusError
	default:
		return toolStatusOK
	}
}

func formatPrunedToolOutput(toolName, target string, status toolOutputStatus, origBytes int) string {
	return fmt.Sprintf(
		"%s %s target=%s status=%s original_bytes=%d]",
		prunedToolOutputPrefix,
		toolName,
		target,
		status,
		origBytes,
	)
}

func scanRedundantRefetches(
	sessionID string,
	msgs []NormalizedMessage,
	toolCallByID map[string]ToolCallRef,
	prunedToolIDs map[string]struct{},
	tracker *SessionTracker,
) int {
	prunedState, alreadyCounted := tracker.snapshotSession(sessionID)
	var newlyCounted []string
	redundantCount := 0

	for i := range msgs {
		m := &msgs[i]

		// 1. Inspect assistant tool calls chronologically.
		if m.Role == RoleAssistant {
			for _, tc := range collectMessageToolCalls(*m) {
				kind := classifyToolAction(tc)
				normTool := normalizeToolName(tc.Name)
				normPath := normalizeFilePath(tc.TargetPath)

				switch kind {
				case toolActionWrite:
					if normPath != "" {
						clearPrunedPath(prunedState, normPath)
					}
				case toolActionShell:
					invalidateShellWrites(prunedState, tc.Command)
				case toolActionRead:
					if normTool == "" || normPath == "" {
						continue
					}
					key := toolPathKey{tool: normTool, path: normPath}
					rec, wasPruned := prunedState[key]
					if !wasPruned {
						continue
					}
					// Do not count the original pruned tool call as a re-fetch of itself.
					if tc.ID != "" && tc.ID == rec.originCallID {
						continue
					}
					if tc.ID == "" && rec.originMsgIdx >= 0 && i <= rec.originMsgIdx {
						continue
					}
					// Avoid double-counting historical re-fetches across turns in the same session.
					if tc.ID != "" {
						if _, seen := alreadyCounted[tc.ID]; seen {
							continue
						}
						alreadyCounted[tc.ID] = struct{}{}
						newlyCounted = append(newlyCounted, tc.ID)
					}
					redundantCount++
				}
			}
		}

		// 2. Inspect tool results (OpenAI tool messages & Anthropic tool_result blocks).
		if m.Role == RoleTool {
			callID := m.ToolCallID
			isPrunedNow := isToolCallPruned(callID, m.Content, prunedToolIDs)
			updatePrunedStateFromResult(prunedState, toolCallByID, callID, i, isPrunedNow)
		} else if m.Role == RoleUser && len(m.Parts) > 0 {
			for j := range m.Parts {
				p := &m.Parts[j]
				if p.Type != "tool_result" {
					continue
				}
				callID := p.ToolUseID
				if callID == "" {
					callID = m.ToolCallID
				}
				text, _ := extractToolResultContent(p.Content)
				isPrunedNow := isToolCallPruned(callID, text, prunedToolIDs)
				updatePrunedStateFromResult(prunedState, toolCallByID, callID, i, isPrunedNow)
			}
		}
	}

	tracker.commitSession(sessionID, prunedState, newlyCounted)
	return redundantCount
}

func isToolCallPruned(callID, content string, prunedToolIDs map[string]struct{}) bool {
	if callID != "" {
		if _, ok := prunedToolIDs[callID]; ok {
			return true
		}
	}
	return strings.HasPrefix(strings.TrimSpace(content), prunedToolOutputPrefix)
}

func updatePrunedStateFromResult(
	prunedState map[toolPathKey]prunedFileRecord,
	toolCallByID map[string]ToolCallRef,
	callID string,
	msgIdx int,
	isPruned bool,
) {
	if callID == "" {
		return
	}
	ref, ok := toolCallByID[callID]
	if !ok {
		return
	}
	if classifyToolAction(ref) != toolActionRead {
		return
	}
	normTool := normalizeToolName(ref.Name)
	normPath := normalizeFilePath(ref.TargetPath)
	if normTool == "" || normPath == "" {
		return
	}
	key := toolPathKey{tool: normTool, path: normPath}
	if isPruned {
		prunedState[key] = prunedFileRecord{
			originCallID: callID,
			originMsgIdx: msgIdx,
		}
	} else {
		// Fresh, unpruned tool output restores visibility of this file until it
		// ages out and is pruned in a later turn.
		delete(prunedState, key)
	}
}

func clearPrunedPath(prunedState map[toolPathKey]prunedFileRecord, normPath string) {
	for k := range prunedState {
		if k.path == normPath {
			delete(prunedState, k)
		}
	}
}

func invalidateShellWrites(prunedState map[toolPathKey]prunedFileRecord, cmd string) {
	if len(prunedState) == 0 || strings.TrimSpace(cmd) == "" {
		return
	}
	lower := strings.ToLower(cmd)
	// Broad workspace mutations invalidate all tracked pruned paths.
	for _, broad := range []string{
		"git checkout", "git reset", "git pull", "git merge", "git rebase",
		"git apply", "git stash", "patch ", "gofmt -w",
	} {
		if strings.Contains(lower, broad) {
			clear(prunedState)
			return
		}
	}

	looksLikeWrite := strings.Contains(cmd, ">") ||
		strings.Contains(lower, "tee ") ||
		strings.Contains(lower, "sed -i") ||
		strings.Contains(lower, "perl -i") ||
		strings.Contains(lower, "mv ") ||
		strings.Contains(lower, "cp ") ||
		strings.Contains(lower, "rm ") ||
		strings.Contains(lower, "touch ") ||
		strings.Contains(lower, "truncate ") ||
		strings.Contains(lower, "chmod ") ||
		strings.Contains(lower, "cat <<")

	if !looksLikeWrite {
		return
	}
	for k := range prunedState {
		base := filepath.Base(k.path)
		if strings.Contains(cmd, k.path) || (base != "" && base != "." && base != "/" && strings.Contains(cmd, base)) {
			delete(prunedState, k)
		}
	}
}

func classifyToolAction(tc ToolCallRef) toolActionKind {
	name := normalizeToolName(tc.Name)
	if name == "" {
		return toolActionOther
	}

	// Anthropic's text-editor tool multiplexes read/write via "command".
	if name == "str_replace_editor" || name == "str_replace_based_edit_tool" {
		if strings.EqualFold(strings.TrimSpace(tc.Command), "view") {
			return toolActionRead
		}
		return toolActionWrite
	}

	switch name {
	case "read_file", "read", "view_file", "view", "cat", "open_file",
		"file_read", "get_file", "read_file_content", "get_file_contents",
		"inspect_file", "show_file", "fs_read", "read_text_file",
		"view_file_outline", "view_code_item":
		return toolActionRead

	case "write_file", "write", "write_to_file", "edit_file", "edit",
		"patch", "patch_file", "apply_patch", "str_replace",
		"replace_file_content", "multi_replace_file_content",
		"create_file", "update_file", "save_file", "delete_file",
		"remove_file", "rename_file", "move_file", "modify_file",
		"insert_text", "rewrite_file", "file_write", "file_edit",
		"multi_edit", "notebook_edit":
		return toolActionWrite

	case "bash", "run_command", "shell", "exec", "execute_command",
		"terminal", "sh", "zsh", "cmd", "run_shell_command":
		return toolActionShell

	default:
		return toolActionOther
	}
}

func normalizeToolName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return ""
	}
	// Strip namespace prefixes like "default_api:read_file", "mcp__fs__read_file", "tools.read_file".
	if idx := strings.LastIndex(n, "__"); idx >= 0 && idx+2 < len(n) {
		n = n[idx+2:]
	}
	if idx := strings.LastIndexAny(n, ".:/"); idx >= 0 && idx+1 < len(n) {
		n = n[idx+1:]
	}
	return n
}

func normalizeFilePath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, "\"'`")
	if p == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(p), "file://") {
		p = p[len("file://"):]
	}
	p = filepath.ToSlash(filepath.Clean(p))
	if p == "." {
		return ""
	}
	return p
}

func cloneMessages(msgs []NormalizedMessage) []NormalizedMessage {
	if msgs == nil {
		return nil
	}
	out := make([]NormalizedMessage, len(msgs))
	for i := range msgs {
		m := msgs[i]
		if len(m.Parts) > 0 {
			parts := make([]ContentPart, len(m.Parts))
			for j := range m.Parts {
				p := m.Parts[j]
				p.Input = cloneBytes(p.Input)
				p.Content = cloneBytes(p.Content)
				p.Raw = cloneBytes(p.Raw)
				p.Extra = cloneRawMap(p.Extra)
				parts[j] = p
			}
			m.Parts = parts
		}
		if len(m.ToolCalls) > 0 {
			calls := make([]ToolCallRef, len(m.ToolCalls))
			for j := range m.ToolCalls {
				tc := m.ToolCalls[j]
				tc.Raw = cloneBytes(tc.Raw)
				calls[j] = tc
			}
			m.ToolCalls = calls
		}
		m.Extra = cloneRawMap(m.Extra)
		m.Raw = cloneBytes(m.Raw)
		out[i] = m
	}
	return out
}

func cloneBytes(b json.RawMessage) json.RawMessage {
	if b == nil {
		return nil
	}
	cp := make(json.RawMessage, len(b))
	copy(cp, b)
	return cp
}

func cloneRawMap(src map[string]json.RawMessage) map[string]json.RawMessage {
	if src == nil {
		return nil
	}
	dst := make(map[string]json.RawMessage, len(src))
	for k, v := range src {
		dst[k] = cloneBytes(v)
	}
	return dst
}

func flattenPartsText(parts []ContentPart) string {
	var b strings.Builder
	for i := range parts {
		p := &parts[i]
		if p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
		if len(p.Content) > 0 {
			txt, _ := extractToolResultContent(p.Content)
			if txt != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(txt)
			}
		}
	}
	return b.String()
}

func buildRecentCorpus(recent []NormalizedMessage) string {
	var b strings.Builder
	for i := range recent {
		m := &recent[i]
		if m.Content != "" {
			b.WriteString(m.Content)
			b.WriteByte('\n')
		}
		if len(m.Parts) > 0 {
			b.WriteString(flattenPartsText(m.Parts))
			b.WriteByte('\n')
		}
	}
	return normalizeForDedup(b.String())
}

func normalizeForDedup(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func isMemoryInCorpus(normMem, normCorpus string) bool {
	if normMem == "" || normCorpus == "" {
		return false
	}
	if strings.Contains(normCorpus, normMem) {
		return true
	}
	// Check substantial substring overlap (75% leading/trailing window) for
	// longer memory records so minor wording wrappers still deduplicate cleanly.
	if len(normMem) >= 60 {
		win := (len(normMem) * 3) / 4
		if strings.Contains(normCorpus, normMem[:win]) || strings.Contains(normCorpus, normMem[len(normMem)-win:]) {
			return true
		}
	}
	return false
}

func recordTokenCost(rec MemoryRecord, trimmedContent string) int {
	if rec.TokenCount > 0 {
		return rec.TokenCount
	}
	return EstimateTokens(trimmedContent)
}

func formatStaticMemoryBlock(pinned, global []MemoryRecord) string {
	if len(pinned) == 0 && len(global) == 0 {
		return ""
	}
	combined := make([]MemoryRecord, 0, len(pinned)+len(global))
	combined = append(combined, pinned...)
	combined = append(combined, global...)
	scopeLabel := "pinned"
	if len(pinned) == 0 {
		scopeLabel = "global"
	}
	return formatMemoryBlock(scopeLabel, combined)
}

func formatMemoryBlock(scope string, records []MemoryRecord) string {
	if len(records) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<project-memory scope=%q>\n", scope)
	for _, rec := range records {
		b.WriteString("- ")
		b.WriteString(strings.TrimSpace(rec.Content))
		b.WriteByte('\n')
	}
	b.WriteString("</project-memory>")
	return b.String()
}

func findEpisodicTargetIndex(msgs []NormalizedMessage) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if isCleanUserMessage(msgs[i]) {
			return i
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == RoleUser {
			return i
		}
	}
	return -1
}

func appendTextToMessage(m *NormalizedMessage, suffix string) {
	if m.HasParts && len(m.Parts) > 0 {
		m.Parts = append(m.Parts, ContentPart{
			Type:     "text",
			Text:     strings.TrimPrefix(suffix, "\n\n"),
			Modified: true,
		})
		if m.Content != "" {
			m.Content += suffix
		}
		return
	}
	if m.Content == "" {
		m.Content = strings.TrimPrefix(suffix, "\n\n")
	} else {
		m.Content += suffix
	}
}

func prependTextToUserMessage(m *NormalizedMessage, prefix string) {
	if m.HasParts && len(m.Parts) > 0 {
		// Keep any leading Anthropic tool_result blocks ahead of text blocks.
		insertAt := 0
		for insertAt < len(m.Parts) && m.Parts[insertAt].Type == "tool_result" {
			insertAt++
		}
		part := ContentPart{
			Type:     "text",
			Text:     strings.TrimSuffix(prefix, "\n\n"),
			Modified: true,
		}
		next := make([]ContentPart, 0, len(m.Parts)+1)
		next = append(next, m.Parts[:insertAt]...)
		next = append(next, part)
		next = append(next, m.Parts[insertAt:]...)
		m.Parts = next
		if m.Content != "" {
			m.Content = prefix + m.Content
		}
		return
	}
	if m.Content == "" {
		m.Content = strings.TrimSuffix(prefix, "\n\n")
	} else {
		m.Content = prefix + m.Content
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
