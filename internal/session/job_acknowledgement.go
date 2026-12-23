package session

import (
	"encoding/json"

	"ttc/internal/jobs"
	"ttc/internal/llm"
)

// noticeDelivery decodes only fields needed to acknowledge projected notices.
// Live tool results carry typed receipts and need no JSON round trip.
type noticeDelivery struct {
	Type              string  `json:"type"`
	ID                string  `json:"wakeup_id"`
	Fired             int     `json:"fired_count"`
	JobID             string  `json:"job_id"`
	Status            string  `json:"status"`
	Truncated         bool    `json:"truncated"`
	DeliveryTruncated bool    `json:"delivery_truncated"`
	AssignmentStatus  string  `json:"assignment_status"`
	Answer            *string `json:"answer"`
	AnswerTruncated   bool    `json:"answer_truncated"`
}

func decodeNoticeDelivery(m llm.Message) noticeDelivery {
	var n noticeDelivery
	if m.Type != llm.TypeRuntimeNotification || json.Unmarshal([]byte(m.Content), &n) != nil {
		return noticeDelivery{}
	}
	return n
}

func (n noticeDelivery) receipt() *jobs.Receipt {
	truncated := n.Truncated || n.DeliveryTruncated
	switch n.Type {
	case "job_exit":
		return jobs.CompletionReceipt(n.JobID, n.Status, truncated, nil)
	case "child_turn_finished":
		return jobs.CompletionReceipt(n.JobID, n.AssignmentStatus, truncated || n.AnswerTruncated, n.Answer)
	}
	return nil
}
