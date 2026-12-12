package workflow

import (
	"XFeedSystem/internal/llm"
	"context"
	"fmt"
	"math"
	"strings"
)

const (
	auditDecisionPass      = "PASS"
	auditDecisionReject    = "REJECT"
	auditDecisionUncertain = "UNCERTAIN"
)

type auditOutput struct {
	Decision   string  `json:"decision"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason"`
}

const auditSystemPrompt = `You are a content safety auditor for a community platform.
Evaluate the user's note title and content for policy violations (illegal content, hate speech, harassment, pornography, violence, fraud, or spam).
Return ONLY a single valid JSON object with no markdown fences and no extra text, using this exact schema:
{
  "decision": "PASS" | "REJECT" | "UNCERTAIN",
  "confidence": 0.0 to 1.0,
  "reason": "brief explanation"
}
Rules:
- Use "PASS" if clearly safe.
- Use "REJECT" if clearly violating policy.
- Use "UNCERTAIN" if borderline or ambiguous, and set confidence below 0.80.`

func auditJSONSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"decision", "confidence", "reason"},
		"properties": map[string]any{
			"decision": map[string]any{
				"type": "string",
				"enum": []string{auditDecisionPass, auditDecisionReject, auditDecisionUncertain},
			},
			"confidence": map[string]any{
				"type":    "number",
				"minimum": 0,
				"maximum": 1,
			},
			"reason": map[string]any{
				"type": "string",
			},
		},
	}
}
func validateAuditOutput(out auditOutput) error {
	text := strings.ToUpper(strings.TrimSpace(out.Decision))
	if text != auditDecisionPass && text != auditDecisionReject && text != auditDecisionUncertain {
		return fmt.Errorf("invalid audit decision: %q", out.Decision)
	}
	if math.IsNaN(out.Confidence) || math.IsInf(out.Confidence, 0) || out.Confidence < 0 || out.Confidence > 1 {
		return fmt.Errorf("audit confidence %v out of [0,1]", out.Confidence)
	}
	return nil
}
func buildAuditRequest(model, title, plainText string) llm.ChatRequest {
	return llm.ChatRequest{
		Model:          model,
		Temperature:    0,
		JSONSchemaName: "audit",
		JSONSchema:     auditJSONSchema(),
		SystemPrompt:   auditSystemPrompt,
		UserPrompt:     strings.TrimSpace(title) + " " + truncateRunes(plainText, 2000),
	}
}
func (e *Engine) runAudit(ctx context.Context, title, plainText string) (decision, route string, usage llm.Usage, err error) {
	//小模型初筛
	smallReq := buildAuditRequest(e.cfg.SmallModel, title, plainText)
	smallOut, smallUsage, err := llm.ChatTyped(ctx, e.client, smallReq, validateAuditOutput)
	route = AuditRouteSmallModel
	usage = smallUsage
	if err != nil {
		return "", route, usage, err
	}
	smallDecision := strings.ToUpper(strings.TrimSpace(smallOut.Decision))
	needLarge := smallDecision == auditDecisionUncertain || smallOut.Confidence < e.cfg.AuditConfidenceThreshold
	if !needLarge {
		return smallDecision, AuditRouteSmallModel, usage, nil
	}

	//大模型复核
	largeReq := buildAuditRequest(e.cfg.LargeModel, title, plainText)
	largeOut, largeUsage, err := llm.ChatTyped(ctx, e.client, largeReq, validateAuditOutput)
	route = AuditRouteLargeModel
	usage.PromptTokens += largeUsage.PromptTokens
	usage.CompletionTokens += largeUsage.CompletionTokens
	if err != nil {
		return "", route, usage, err
	}

	finalDecision := strings.ToUpper(strings.TrimSpace(largeOut.Decision))
	if finalDecision == auditDecisionUncertain {
		return auditDecisionReject, AuditRouteLargeModel, usage, nil
	}
	return finalDecision, AuditRouteLargeModel, usage, nil
}
