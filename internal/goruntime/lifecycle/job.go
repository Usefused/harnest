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
	// Subject is the owner of a skill catalogue that is not shared by the whole agent.
	Subject string
	From    int
	To      int
	Idle    bool
}

// Input encodes the job for the scheduler.
func (j Job) Input() map[string]any {
	return map[string]any{
		"run_id": j.RunID, "session_id": j.SessionID, "agent": j.Agent, "subject": j.Subject,
		"from": j.From, "to": j.To, "idle": j.Idle,
	}
}

// JobFromInput decodes a scheduled job. Values may have passed through JSON.
func JobFromInput(input map[string]any) Job {
	var job Job
	job.RunID, _ = input["run_id"].(string)
	job.SessionID, _ = input["session_id"].(string)
	job.Agent, _ = input["agent"].(string)
	job.Subject, _ = input["subject"].(string)
	job.Idle, _ = input["idle"].(bool)
	from, _ := agentir.SettingNumber(input["from"])
	to, _ := agentir.SettingNumber(input["to"])
	job.From, job.To = int(from), int(to)
	return job
}
