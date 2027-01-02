package api

import (
	"strings"
	"testing"

	"github.com/lzq70112/agentsdk-go/pkg/runtime/skills"
	"github.com/lzq70112/agentsdk-go/pkg/runtime/subagents"
)

// 票 T28/#77：skills 与 subagents 同名覆盖行为统一——都报错丢弃并提示来源。
func TestDuplicateRegistrationsErrorWithSource(t *testing.T) {
	skillErrs := []error{}
	mergeSkillRegistrations(
		nil,
		[]skills.SkillRegistration{{Definition: skills.Definition{Name: "dup", Description: "fs"}, Handler: skills.HandlerFunc(noopSkillHandler)}},
		[]SkillRegistration{{Definition: skills.Definition{Name: "dup", Description: "manual"}, Handler: skills.HandlerFunc(noopSkillHandler)}},
		&skillErrs,
	)
	found := false
	for _, err := range skillErrs {
		if strings.Contains(err.Error(), "dup") && strings.Contains(err.Error(), "manual") {
			found = true
		}
	}
	if !found {
		t.Fatalf("skill 同名覆盖应报错并提示来源, errs=%v", skillErrs)
	}

	subErrs := []error{}
	mergeSubagentRegistrations(
		nil,
		[]SubagentRegistration{{Definition: subagents.Definition{Name: "dup", Description: "manual"}, Handler: subagents.HandlerFunc(noopSubagentHandler)}},
		[]subagents.SubagentRegistration{{Definition: subagents.Definition{Name: "dup", Description: "project"}, Handler: subagents.HandlerFunc(noopSubagentHandler)}},
		&subErrs,
	)
	found = false
	for _, err := range subErrs {
		if strings.Contains(err.Error(), "dup") && strings.Contains(err.Error(), "project") {
			found = true
		}
	}
	if !found {
		t.Fatalf("subagent 同名覆盖应报错并提示来源, errs=%v", subErrs)
	}
}
