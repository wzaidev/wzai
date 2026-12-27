package skills

// 本文件实现技能库的整合（consolidation），对应 Hermes agent/curator.py。
//
// 问题：agent 不断沉淀技能，技能库会长出一堆**重叠**的技能——
// “部署服务”“部署服务到生产”“生产部署流程”其实是同一类事。
// Hermes 的 curator 会定期把它们合并成一本**类级别**伞形技能，
// 让技能库保持“少量伞形 + 少量支撑文件”的形状。
//
// Go 版分两层：
//  1. **确定性审计**（本文件）：用工具调用证据发现重叠——
//     当一次 skill_update/skill_create 作用于技能 B、而 B 的内容里
//     引用了技能 A 的名字时，说明 A 被 B 吸收了。
//     这与 Hermes 的 _classify_removed_skills 同构。
//  2. **模型裁决**（`internal/maisaka/self_review.go` 的复盘者）：
//     判断“该合并到哪本”以及合并理由。
//
// 确定性审计的价值：它不需要模型就能发现“确实有重叠”，
// 而模型裁决负责决定语义上的归并。两者结合才安全——
// 只靠模型可能幻觉出并不存在的伞形技能。

import (
	"sort"
	"strings"
	"time"
)

// ConsolidationAction 是一个整合动作。
type ConsolidationAction string

const (
	// ActionMerge 表示把 From 合并进 Into。
	ActionMerge ConsolidationAction = "merge"
	// ActionPrune 表示直接删掉 From（不合并到任何技能）。
	ActionPrune ConsolidationAction = "prune"
)

// Consolidation 是一条整合记录。
type Consolidation struct {
	// Action 是 merge 或 prune。
	Action ConsolidationAction
	// From 是被合并/删除的技能名。
	From string
	// Into 是合并目标（prune 时为空）。
	Into string
	// Reason 是理由（一句话）。
	Reason string
	// Evidence 是工具调用证据（确定性审计填）。
	Evidence string
	// Source 是判定来源（"tool-call audit" / "model"）。
	Source string
}

// SkillAction 是一次技能工具调用（审计输入）。
type SkillAction struct {
	// Action 是工具动作（create/update/delete/view/list）。
	Action string
	// Name 是作用的技能名。
	Name string
	// Body 是写入的正文（用于检测引用）。
	Body string
	// Description 是描述。
	Description string
}

// nameNeedles 返回技能名的匹配形式（连字符/下划线互换）。
//
// 对齐 Hermes 的 needles = {name, name.replace("-","_"), name.replace("_","-")}：
// 技能名的写法差异不应该让审计漏掉重叠。
func nameNeedles(name string) []string {
	if name == "" {
		return nil
	}
	needles := []string{name}
	if strings.Contains(name, "-") {
		needles = append(needles, strings.ReplaceAll(name, "-", "_"))
	}
	if strings.Contains(name, "_") {
		needles = append(needles, strings.ReplaceAll(name, "_", "-"))
	}
	return needles
}

// findReference 在正文里找技能名的引用，返回命中的字段名。
func findReference(action SkillAction, needles []string) string {
	haystacks := []struct {
		field string
		text  string
	}{
		{"body", action.Body},
		{"description", action.Description},
	}
	for _, hay := range haystacks {
		lower := strings.ToLower(hay.text)
		if lower == "" {
			continue
		}
		for _, needle := range needles {
			if strings.Contains(lower, strings.ToLower(needle)) {
				return hay.field
			}
		}
	}
	return ""
}

// AuditSkillConsolidation 用工具调用证据审计技能重叠。
//
// 规则（对齐 Hermes 的 _classify_removed_skills）：
//   - 一次技能写入调用作用于**另一个**技能 B（且 B 仍存在），
//     而 B 的正文/描述里引用了技能 A 的名字 → A 被 B 吸收（merge）；
//   - 否则 A 没有合并目标 → prune。
//
// surviving 是当前仍存在的技能名集合（合并目标必须在其中）。
//
// 返回的动作按 From 名字排序，保证结果稳定可测。
func AuditSkillConsolidation(actions []SkillAction, surviving map[string]struct{}) []Consolidation {
	out := make([]Consolidation, 0)
	// 先收集被删除/被替换的技能名（删除动作直接算 removed）。
	removed := make([]string, 0)
	for _, action := range actions {
		if strings.EqualFold(action.Action, "delete") && action.Name != "" {
			removed = append(removed, action.Name)
		}
	}
	if len(removed) == 0 {
		return out
	}

	for _, name := range removed {
		needles := nameNeedles(name)
		merged := false
		for _, action := range actions {
			target := strings.TrimSpace(action.Name)
			// 对自己动手、或对不存在的技能动手，都不算吸收证据。
			if target == "" || target == name {
				continue
			}
			if _, ok := surviving[target]; !ok {
				continue
			}
			field := findReference(action, needles)
			if field == "" {
				continue
			}
			out = append(out, Consolidation{
				Action:   ActionMerge,
				From:     name,
				Into:     target,
				Reason:   "内容已被 " + target + " 引用",
				Evidence: "skill_" + action.Action + " on '" + target + "' referenced '" + name + "' in " + field,
				Source:   "tool-call audit",
			})
			merged = true
			break
		}
		if !merged {
			out = append(out, Consolidation{
				Action: ActionPrune,
				From:   name,
				Reason: "没有找到吸收它的技能",
				Source: "tool-call audit",
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].From < out[j].From })
	return out
}

// OverlapCandidate 是一对疑似重叠的技能。
type OverlapCandidate struct {
	// A 与 B 是两本技能名（按字母序，A < B）。
	A string
	B string
	// Similarity 是相似度（0~1）。
	Similarity float64
	// Reason 是判定理由。
	Reason string
}

// DetectOverlaps 在技能库中发现疑似重叠的技能对。
//
// 判定依据（确定性，不依赖模型）：
//   - 名称词元高度重合（Jaccard 相似度）；
//   - 描述词元高度重合。
//
// 只报告**足够像**的候选（阈值默认 0.6），并要求两者都有实质内容——
// 名字像但描述完全不同的技能往往确实是两回事。
func DetectOverlaps(entries []Entry, bodies map[string]string, threshold float64) []OverlapCandidate {
	if threshold <= 0 {
		threshold = 0.6
	}
	// 描述索引。
	descs := make(map[string]string, len(entries))
	for _, e := range entries {
		descs[e.Name] = e.Description
	}

	out := make([]OverlapCandidate, 0)
	for i := 0; i < len(entries); i++ {
		for j := i + 1; j < len(entries); j++ {
			a, b := entries[i], entries[j]
			nameSim := jaccard(tokenizeName(a.Name), tokenizeName(b.Name))
			descSim := jaccard(tokenizeName(descs[a.Name]), tokenizeName(descs[b.Name]))
			sim := nameSim
			if descSim > sim {
				sim = descSim
			}
			if sim < threshold {
				continue
			}
			// 两本都没有实质正文时不算重叠（都是空壳）。
			if len(strings.TrimSpace(bodies[a.Name])) == 0 && len(strings.TrimSpace(bodies[b.Name])) == 0 {
				continue
			}
			aName, bName := a.Name, b.Name
			if bName < aName {
				aName, bName = bName, aName
			}
			reason := "名称相似度 " + formatSimilarity(nameSim)
			if descSim >= threshold {
				reason = "描述相似度 " + formatSimilarity(descSim)
			}
			out = append(out, OverlapCandidate{A: aName, B: bName, Similarity: sim, Reason: reason})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		if out[i].A != out[j].A {
			return out[i].A < out[j].A
		}
		return out[i].B < out[j].B
	})
	return out
}

// tokenizeName 把名称/描述切成词元。
//
// 中文按字切、英文数字按词切（与检索层的分词思路一致）。
func tokenizeName(text string) []string {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return nil
	}
	tokens := make([]string, 0, 8)
	current := strings.Builder{}
	flush := func() {
		if current.Len() > 0 {
			tokens = append(tokens, current.String())
			current.Reset()
		}
	}
	for _, r := range text {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			current.WriteRune(r)
		case r >= 0x4e00 && r <= 0x9fff:
			flush()
			tokens = append(tokens, string(r))
		default:
			flush()
		}
	}
	flush()
	return tokens
}

// jaccard 计算两个词元集合的 Jaccard 相似度。
func jaccard(a, b []string) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	setA := make(map[string]struct{}, len(a))
	for _, t := range a {
		setA[t] = struct{}{}
	}
	setB := make(map[string]struct{}, len(b))
	for _, t := range b {
		setB[t] = struct{}{}
	}
	inter := 0
	for t := range setA {
		if _, ok := setB[t]; ok {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// formatSimilarity 把相似度格式化成百分比字符串。
func formatSimilarity(sim float64) string {
	return strings.TrimSuffix(strings.TrimRight(formatFloat(sim*100), "0"), ".") + "%"
}

// formatFloat 是最小化的浮点格式化（避免引入 fmt 的性能开销）。
func formatFloat(v float64) string {
	whole := int(v)
	frac := int((v - float64(whole)) * 10)
	return itoaCurator(whole) + "." + itoaCurator(frac)
}

// itoaCurator 是 curator 内部的整数转字符串。
func itoaCurator(i int) string {
	if i == 0 {
		return "0"
	}
	neg := i < 0
	if neg {
		i = -i
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		pos--
		buf[pos] = '-'
	}
	return string(buf[pos:])
}

// MergePlan 是一次整合的执行计划。
type MergePlan struct {
	// Actions 是要执行的动作。
	Actions []Consolidation
	// Timestamp 是计划生成时间。
	Timestamp time.Time
	// DryRun 为真表示只出计划、不执行。
	DryRun bool
}

// PlanConsolidation 汇总审计与模型裁决，生成最终执行计划。
//
// 优先级（对齐 Hermes 的 _reconcile_classification）：
//  1. 模型在删除时声明的吸收目标（absorbed_into）最权威；
//  2. 模型声明的合并（into 存在于 surviving）；
//  3. 工具调用审计发现的合并；
//  4. 其余一律 prune。
//
// modelActions 是模型给出的裁决（可为空）。
func PlanConsolidation(modelActions []Consolidation, auditActions []Consolidation, surviving map[string]struct{}) MergePlan {
	auditByFrom := make(map[string]Consolidation, len(auditActions))
	for _, a := range auditActions {
		auditByFrom[a.From] = a
	}
	modelByFrom := make(map[string]Consolidation, len(modelActions))
	for _, a := range modelActions {
		modelByFrom[a.From] = a
	}

	names := make([]string, 0, len(auditByFrom)+len(modelByFrom))
	seen := make(map[string]struct{})
	for name := range auditByFrom {
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for name := range modelByFrom {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	// **模型裁决的技能名排在前面**：模型可能把方向反过来（例如审计说 A→B，
	// 模型说 B→A）。按名字排序会让先遇到的那条占位，后面的被当成冲突丢掉，
	// 于是模型的裁决被静默忽略。模型优先必须体现在处理顺序上。
	sort.Slice(names, func(i, j int) bool {
		_, modelI := modelByFrom[names[i]]
		_, modelJ := modelByFrom[names[j]]
		if modelI != modelJ {
			return modelI
		}
		return names[i] < names[j]
	})

	out := make([]Consolidation, 0, len(names))
	for _, name := range names {
		model, hasModel := modelByFrom[name]
		audit, hasAudit := auditByFrom[name]
		switch {
		case hasModel && model.Action == ActionMerge && model.Into != "":
			if _, ok := surviving[model.Into]; ok {
				out = append(out, model)
				continue
			}
			// 模型指向了不存在的伞形技能：回退到审计结果。
			if hasAudit && audit.Action == ActionMerge {
				out = append(out, audit)
				continue
			}
			out = append(out, Consolidation{
				Action: ActionPrune, From: name,
				Reason: "合并目标不存在：" + model.Into,
				Source: "fallback",
			})
		case hasModel && model.Action == ActionPrune:
			out = append(out, model)
		case hasAudit:
			out = append(out, audit)
		default:
			out = append(out, Consolidation{
				Action: ActionPrune, From: name,
				Reason: "无合并证据", Source: "no-evidence fallback",
			})
		}
	}

	// 模型把方向反过来时，审计给出的相反动作必须丢弃——
	// 否则会出现“A 合并进 B”同时“B 合并进 A”，互相吞掉对方。
	out = dropConflictingActions(out)

	return MergePlan{Actions: out, Timestamp: time.Now()}
}

// dropConflictingActions 丢弃互相冲突的合并动作。
//
// 冲突定义：动作 X 说 A→B，动作 Y 说 B→A。这两个不能同时执行。
// 保留**先出现**的那个（模型裁决在前），丢弃后出现的。
func dropConflictingActions(actions []Consolidation) []Consolidation {
	mergedInto := make(map[string]string, len(actions))
	out := make([]Consolidation, 0, len(actions))
	for _, action := range actions {
		if action.Action == ActionMerge && action.Into != "" {
			if prev, ok := mergedInto[action.Into]; ok && prev == action.From {
				// 反向冲突：保留先出现的那条。
				continue
			}
			// 如果本条的目的地已经被别人吸收，跳过（避免链式吞并）。
			if _, taken := mergedInto[action.From]; taken {
				continue
			}
			mergedInto[action.From] = action.Into
		}
		out = append(out, action)
	}
	return out
}
