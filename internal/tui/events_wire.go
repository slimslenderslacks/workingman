package tui

import (
	"time"

	"github.com/slimslenderslacks/work/internal/postoffice"
)

// The event store's view of the API's resources (docs/proposals/
// workingman-gui.md §A.1) and event payloads (§A.3.3): only the fields the
// TUI renders, decoded from each event's JSON data. They mirror the daemon's
// types (internal/daemon ProjectSummary, TaskResource, SessionResource,
// MessageResource and the *Event payloads) without importing the daemon, so
// the store only ever sees the API's wire format.

// wireProject is a project resource (ProjectSummary).
type wireProject struct {
	ID          string `json:"id"`
	WorkStream  string `json:"work_stream"`
	Path        string `json:"path"`
	Status      string `json:"status"`
	Blocked     string `json:"blocked_reason"`
	Branch      string `json:"branch"`
	Description string `json:"description"`
	LoadError   string `json:"load_error"`
	Flags       struct {
		Archive    bool `json:"archive"`
		Hidden     bool `json:"hidden"`
		WatchingPR bool `json:"watching_pr"`
	} `json:"flags"`
	Cron        string            `json:"cron"`
	CronActive  bool              `json:"cron_active"`
	MaxParallel int               `json:"max_parallel_tasks"`
	Parallelism string            `json:"parallelism"`
	PullReqs    []wirePullRequest `json:"pull_requests"`
	CommitQueue []string          `json:"commit_queue"`
	CreatedAt   *time.Time        `json:"created_at"`
	UpdatedAt   time.Time         `json:"updated_at"`
	Live        *wireLive         `json:"live"`
}

// wirePullRequest is a project's pull_requests[] entry.
type wirePullRequest struct {
	Repo    string `json:"repo"`
	Number  int    `json:"number"`
	URL     string `json:"url"`
	HeadSHA string `json:"head_sha"`
	State   string `json:"state"`
}

// wireLive is a project's live block (ProjectLive).
type wireLive struct {
	RunningTasks        []string `json:"running_tasks"`
	Integrating         string   `json:"integrating"`
	CommitReserved      bool     `json:"commit_reserved"`
	WolfInFlight        bool     `json:"wolf_in_flight"`
	CleanupInFlight     bool     `json:"cleanup_in_flight"`
	ReviewAgentInFlight bool     `json:"review_agent_in_flight"`
	PlanningFailures    int      `json:"planning_failures"`
	ProjectFailures     int      `json:"project_failures"`
	ReviewErrors        int      `json:"review_errors"`
	ReviewPoll          *struct {
		Schedule string `json:"schedule"`
	} `json:"review_poll"`
	Deferred *wireDeferred `json:"deferred"`
}

// wireDeferred is live.deferred (DeferredInfo).
type wireDeferred struct {
	Overlap       []string `json:"overlap"`
	OverlapDetail []struct {
		Task   string `json:"task"`
		Behind string `json:"behind"`
		Reason string `json:"reason"`
	} `json:"overlap_detail"`
	Cap   bool `json:"cap"`
	Power bool `json:"power"`
}

// wireTask is a task resource (TaskResource).
type wireTask struct {
	Project         string    `json:"project"`
	Name            string    `json:"name"`
	Path            string    `json:"path"`
	Status          string    `json:"status"`
	Attempts        int       `json:"attempts"`
	FailureReason   string    `json:"failure_reason"`
	BlockedReason   string    `json:"blocked_reason"`
	Description     string    `json:"description"`
	DependsOn       []string  `json:"depends_on"`
	Touches         *[]string `json:"touches"`
	Areas           []string  `json:"areas"`
	Exclusive       bool      `json:"exclusive"`
	ExclusiveReason string    `json:"exclusive_reason"`
	Capabilities    struct {
		Model           string   `json:"model"`
		ResolvedModel   string   `json:"resolved_model"`
		Harness         string   `json:"harness"`
		ResolvedHarness string   `json:"resolved_harness"`
		StaticMCPs      []string `json:"static_mcps"`
		Policies        []struct {
			Action   string `json:"action"`
			Type     string `json:"type"`
			Resource string `json:"resource"`
		} `json:"policies"`
	} `json:"capabilities"`
	Worktree      string     `json:"worktree"`
	TaskBranch    string     `json:"task_branch"`
	SucceededAt   *time.Time `json:"succeeded_at"`
	CompletedAt   *time.Time `json:"completed_at"`
	QueuePosition int        `json:"queue_position"`
	WaitingOn     []string   `json:"waiting_on"`
	Integration   *struct {
		Result   string   `json:"result"`
		Repo     string   `json:"repo"`
		Files    []string `json:"files"`
		Attempts int      `json:"attempts"`
	} `json:"integration"`
	Gates []struct {
		Kind     string     `json:"kind"`
		Result   string     `json:"result"`
		Prompt   string     `json:"prompt"`
		At       *time.Time `json:"at"`
		Summary  string     `json:"summary"`
		Findings string     `json:"findings"`
	} `json:"gates"`
	Output struct {
		Summary string `json:"summary"`
		Commits []struct {
			Repo string `json:"repo"`
			Hash string `json:"hash"`
		} `json:"commits"`
		CreatedFiles []string `json:"created_files"`
	} `json:"output"`
}

// wireSession is a session resource (SessionResource).
type wireSession struct {
	ID          string    `json:"id"`
	Key         string    `json:"key"`
	Kind        string    `json:"kind"`
	ProjectPath string    `json:"project_path"`
	Task        string    `json:"task"`
	StartedAt   time.Time `json:"started_at"`
	Interactive bool      `json:"interactive"`
	Status      string    `json:"status"`
	Harness     string    `json:"harness"`
	Model       string    `json:"model"`
	TabName     string    `json:"tab_name"`
	// PromptVersion and PromptCustom are the session's prompt version and
	// whether it is not embedded-only.
	PromptVersion string `json:"prompt_version"`
	PromptCustom  bool   `json:"prompt_custom"`
	Sandbox       *struct {
		Name       string   `json:"name"`
		Workspaces []string `json:"workspaces"`
	} `json:"sandbox"`
	Gateway *struct {
		Servers []string `json:"servers"`
		Dynamic bool     `json:"dynamic"`
	} `json:"gateway"`
}

// wireMessage is a post-office message resource (MessageResource): the
// message's own fields, which share the store's JSON names, and its state.
type wireMessage struct {
	postoffice.Message
	State      string                 `json:"state"`
	Resolution *postoffice.Resolution `json:"resolution"`
}

// The payloads of the events that carry a resource under a key, or only a
// resource's id.
type (
	wireProjectUpdated struct {
		Project wireProject `json:"project"`
	}
	wireProjectLive struct {
		ID   string    `json:"id"`
		Live *wireLive `json:"live"`
	}
	wireProjectRemoved struct {
		ID string `json:"id"`
	}
	wireTaskUpdated struct {
		Task wireTask `json:"task"`
	}
	wireTaskRemoved struct {
		Project string `json:"project"`
		Name    string `json:"name"`
	}
	wireQueueUpdated struct {
		Project        string   `json:"project"`
		CommitQueue    []string `json:"commit_queue"`
		Integrating    string   `json:"integrating"`
		CommitReserved bool     `json:"commit_reserved"`
	}
	wireSessionUpdated struct {
		Session wireSession `json:"session"`
	}
	wireID struct {
		ID string `json:"id"`
	}
)
