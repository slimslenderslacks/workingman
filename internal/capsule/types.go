package capsule

// Kind says which hooks endpoint an event goes to.
type Kind string

const (
	// KindPre is an LLM request, POSTed to {endpoint}/events/pre. Capsule
	// answers it with a verdict.
	KindPre Kind = "pre"
	// KindPost is an LLM response or failure, POSTed to
	// {endpoint}/events/post. It is an observation.
	KindPost Kind = "post"
)

// path is the endpoint suffix for k.
func (k Kind) path() string { return "/events/" + string(k) }

// Message is one conversation turn, flattened to text the way the LiteLLM
// plugin flattens it: role is system, user, assistant or tool.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
	// ToolCalls are the tool_use blocks of an assistant turn.
	ToolCalls []ToolCall `json:"toolCalls,omitempty"`
	// ToolCallID ties a tool-role message to the call it answers.
	ToolCallID string `json:"toolCallId,omitempty"`
}

// ToolCall is one tool invocation the model asked for. Arguments is the
// decoded JSON input (usually an object), or the raw string when it is not
// valid JSON.
type ToolCall struct {
	Name      string `json:"name"`
	ID        string `json:"id,omitempty"`
	Arguments any    `json:"arguments"`
}

// Caller is who the gateway authenticated the call as. It never carries a
// credential: KeyAlias names the key, it is not the key.
type Caller struct {
	KeyHash      string `json:"keyHash,omitempty"`
	KeyAlias     string `json:"keyAlias,omitempty"`
	KeyName      string `json:"keyName,omitempty"`
	TeamID       string `json:"teamId,omitempty"`
	TeamAlias    string `json:"teamAlias,omitempty"`
	OrgID        string `json:"orgId,omitempty"`
	OrgAlias     string `json:"orgAlias,omitempty"`
	ProjectAlias string `json:"projectAlias,omitempty"`
	UserID       string `json:"userId,omitempty"`
	UserEmail    string `json:"userEmail,omitempty"`
	EndUserID    string `json:"endUserId,omitempty"`
	UserAgent    string `json:"userAgent,omitempty"`
}

// RequestContext is where the call came in. Headers must only hold names
// that pass [SafeHeaderName].
type RequestContext struct {
	GatewayName string            `json:"gatewayName,omitempty"`
	Host        string            `json:"host,omitempty"`
	RequesterIP string            `json:"requesterIp,omitempty"`
	RequestID   string            `json:"requestId,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

// PreEvent is the body of events/pre: the whole conversation as sent
// upstream.
type PreEvent struct {
	RequestID string          `json:"requestId"`
	Model     string          `json:"model"`
	Messages  []Message       `json:"messages"`
	User      string          `json:"user,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Caller    *Caller         `json:"caller,omitempty"`
	Request   *RequestContext `json:"request,omitempty"`
}

// PostEvent is the body of events/post: how the call ended. It shares
// RequestID and SessionID with its PreEvent.
type PostEvent struct {
	RequestID        string          `json:"requestId"`
	Model            string          `json:"model"`
	DurationMs       int64           `json:"durationMs"`
	Success          bool            `json:"success"`
	PromptTokens     int             `json:"promptTokens,omitempty"`
	CompletionTokens int             `json:"completionTokens,omitempty"`
	TotalTokens      int             `json:"totalTokens,omitempty"`
	Answer           string          `json:"answer,omitempty"`
	ErrorCode        string          `json:"errorCode,omitempty"`
	ErrorMessage     string          `json:"errorMessage,omitempty"`
	Provider         string          `json:"provider,omitempty"`
	ProviderModel    string          `json:"providerModel,omitempty"`
	CostUsd          *float64        `json:"costUsd,omitempty"`
	SessionID        string          `json:"sessionId,omitempty"`
	Caller           *Caller         `json:"caller,omitempty"`
	Request          *RequestContext `json:"request,omitempty"`
}

// Event is one queued event. Body is a *PreEvent or *PostEvent (anything
// that marshals to the dialect's JSON). Sandbox is not sent; it names the
// sandbox in audit lines.
type Event struct {
	Kind      Kind
	RequestID string
	SessionID string
	Sandbox   string
	Body      any
}

// Verdict is Capsule's answer to a blocking event. Anything other than an
// explicit "deny" is an allow.
type Verdict struct {
	Decision           string   `json:"decision"`
	Reason             string   `json:"reason,omitempty"`
	TriggeredPolicyIDs []string `json:"triggeredPolicyIds,omitempty"`
}

// Deny reports whether the verdict is an explicit deny.
func (v Verdict) Deny() bool { return v.Decision == "deny" }

// DenyReason is the reason, or "policy violation" when Capsule gave none
// (the plugin's default).
func (v Verdict) DenyReason() string {
	if v.Reason == "" {
		return "policy violation"
	}
	return v.Reason
}
