package main

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/OmniBBFB/agent-done/internal/remote"
)

const (
	commandApproval = "item/commandExecution/requestApproval"
	fileApproval    = "item/fileChange/requestApproval"
)

func codexInteraction(method string, params, item map[string]any, session string) (remote.Interaction, bool) {
	card := remote.Interaction{Session: session, ID: remote.NewID()}
	switch method {
	case commandApproval, fileApproval:
		card.Kind = "approval"
		card.Summary, card.Details = approvalDetails(method, params, item)
		card.Details.Reason, _ = clipText(str(params["reason"]), 1024)
		hasTarget := strings.TrimSpace(card.Details.Command) != "" || card.Details.Host != "" ||
			(method == fileApproval && str(params["itemId"]) != "")
		canApprove := offersApprovalDecision(params, "accept") && hasTarget
		card.CanApprove = &canApprove
		return card, true
	case "item/tool/requestUserInput":
		if params["isBlocking"] == false {
			return remote.Interaction{}, false
		}
		card.Kind = "question"

		questions, _ := params["questions"].([]any)
		if len(questions) == 0 || len(questions) > 16 {
			return remote.Interaction{}, false
		}
		seen := make(map[string]bool)
		for _, value := range questions {
			question := object(value)
			id, prompt := str(question["id"]), str(question["question"])
			if question["isSecret"] == true || id == "" || len(id) > 256 || seen[id] ||
				strings.TrimSpace(prompt) == "" || len(prompt) > 1024 {
				return remote.Interaction{}, false
			}
			seen[id] = true
			options, _ := question["options"].([]any)
			if len(options) > 12 {
				return remote.Interaction{}, false
			}
			labels := []string{}
			for _, option := range options {
				label := str(object(option)["label"])
				if strings.TrimSpace(label) == "" || len(label) > 256 || slices.Contains(labels, label) {
					return remote.Interaction{}, false
				}
				labels = append(labels, label)
			}
			card.Questions = append(card.Questions, remote.Question{
				ID: id, Text: prompt, Options: labels, AllowsText: question["isOther"] == true || len(labels) == 0,
			})
		}
		return card, true
	}
	return remote.Interaction{}, false
}

func approvalDetails(method string, params, item map[string]any) (string, *remote.ApprovalDetails) {
	if method == fileApproval {
		details := &remote.ApprovalDetails{Kind: "file_change"}
		if item["type"] == "fileChange" {
			details.Changes = fileChangeText(item["changes"])
		}
		return "请求修改文件", details
	}
	if params["networkApprovalContext"] != nil {
		context := object(params["networkApprovalContext"])
		return "请求访问网络", &remote.ApprovalDetails{
			Kind: "network", Host: strings.TrimSpace(str(context["host"])), Protocol: str(context["protocol"]),
		}
	}
	details := &remote.ApprovalDetails{Kind: "command", Command: str(params["command"]), CWD: str(params["cwd"])}
	if ordinaryCommand(params) && str(params["approvalId"]) == "" && item["type"] == "commandExecution" {
		if details.Command == "" {
			details.Command = str(item["command"])
		}
		if details.CWD == "" {
			details.CWD = str(item["cwd"])
		}
	}
	switch params["kind"] {
	case "humanCommand":
		return "命令需要人工确认", details
	case "writeStdin":
		return "请求向终端输入", details
	default:
		return "请求执行命令", details
	}
}

func fileChangeText(raw any) string {
	changes, _ := raw.([]any)
	var entries []string
	for _, value := range changes {
		change := object(value)
		path := str(change["path"])
		if path == "" {
			return ""
		}
		kind := object(change["kind"])
		var label string
		switch kind["type"] {
		case "add":
			label = "新增 "
		case "delete":
			label = "删除 "
		case "update":
			label = "修改 "
			if move := str(kind["move_path"]); move != "" {
				path += " → " + move
				label = "移动 "
			}
		default:
			return ""
		}
		entry := label + path
		if diff := str(change["diff"]); diff != "" {
			entry += "\n" + diff
		}
		entries = append(entries, entry)
	}
	return strings.Join(entries, "\n\n")
}

func ordinaryCommand(params map[string]any) bool {
	return params["kind"] == nil || params["kind"] == "command"
}

func offersApprovalDecision(params map[string]any, decision string) bool {
	decisions, explicit := params["availableDecisions"].([]any)
	return !explicit || slices.Contains(decisions, any(decision))
}

func denialDecision(params map[string]any) string {
	_, explicit := params["availableDecisions"].([]any)
	if explicit {
		if offersApprovalDecision(params, "decline") {
			return "decline"
		}
		if offersApprovalDecision(params, "cancel") {
			return "cancel"
		}
		return ""
	}
	if params["networkApprovalContext"] != nil {
		return "cancel"
	}
	return "decline"
}

func approvalSnapshot(card *remote.Interaction) string {
	details := card.Details
	if details == nil {
		return ""
	}
	for _, value := range []*string{&details.CWD, &details.Host, &details.Protocol} {
		if preview, clipped := clipText(*value, 4096); clipped {
			*value = preview + "…"
		}
	}
	for _, value := range []*string{&details.Command, &details.Changes} {
		if len(*value) > 16<<10 || len(*value) > 2048 && approvalCardSize(card) > 32<<10 {
			preview, _ := clipText(*value, 2048)
			full := *value
			details.Preview, *value = preview, ""
			return full
		}
	}
	return ""
}

func approvalCardSize(card *remote.Interaction) int {
	raw, _ := json.Marshal(card)
	return len(raw)
}

func codexInteractionResult(card remote.Interaction, reply remote.InteractionReply, denial string) (any, *remote.Problem) {
	invalid := &remote.Problem{Code: "invalid_request"}
	switch card.Kind {
	case "approval":
		if reply.Kind != "approval" {
			return nil, invalid
		}
		switch reply.Decision {
		case "deny":
			if denial == "" {
				return nil, &remote.Problem{Code: "forbidden"}
			}
			return map[string]string{"decision": denial}, nil
		case "allow_once":
			if card.CanApprove == nil || !*card.CanApprove {
				return nil, &remote.Problem{Code: "forbidden"}
			}
			return map[string]string{"decision": "accept"}, nil
		default:
			return nil, invalid
		}
	case "question":
		if reply.Kind != "answer" || len(reply.Answers) != len(card.Questions) {
			return nil, invalid
		}
		answers := make(map[string]map[string][]string, len(card.Questions))
		for _, question := range card.Questions {
			values := reply.Answers[question.ID]
			if len(values) != 1 || strings.TrimSpace(values[0]) == "" || len(values[0]) > 16<<10 ||
				!question.AllowsText && !slices.Contains(question.Options, values[0]) {
				return nil, invalid
			}
			answers[question.ID] = map[string][]string{"answers": values}
		}
		return map[string]any{"answers": answers}, nil
	}
	return nil, invalid
}
