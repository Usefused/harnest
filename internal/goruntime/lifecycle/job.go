// Describes background work with references only, so no conversation text enters the job queue.
package lifecycle

import (
	"harnest.dev/harnest/internal/agentir"
)

// Job points at the finished run that background work reads.
type Job struct {
	RunID     string
	SessionID string
	Agent     string
	From      int
	To        int
	Idle      bool
	// Scheduled is set when a schedule started the run instead of a user.
	Scheduled bool
	// Outcome is what a tool reported about the run, or empty.
	Outcome string
	// SkillName and SkillReason are set when a tool asked for a skill during the run.
	SkillName   string
	SkillReason string
}

// Input encodes the job for the scheduler.
func (j Job) Input() map[string]any {
	return map[string]any{
		"run_id": j.RunID, "session_id": j.SessionID, "agent": j.Agent,
		"from": j.From, "to": j.To, "idle": j.Idle, "scheduled": j.Scheduled,
		"outcome": j.Outcome, "skill_name": j.SkillName, "skill_reason": j.SkillReason,
	}
}

// JobFromInput decodes a scheduled job. Values may have passed through JSON.
func JobFromInput(input map[string]any) Job {
	var job Job
	job.RunID, _ = input["run_id"].(string)
	job.SessionID, _ = input["session_id"].(string)
	job.Agent, _ = input["agent"].(string)
	job.Outcome, _ = input["outcome"].(string)
	job.SkillName, _ = input["skill_name"].(string)
	job.SkillReason, _ = input["skill_reason"].(string)
	job.Idle, _ = input["idle"].(bool)
	job.Scheduled, _ = input["scheduled"].(bool)
	from, _ := agentir.SettingNumber(input["from"])
	to, _ := agentir.SettingNumber(input["to"])
	job.From, job.To = int(from), int(to)
	return job
}
