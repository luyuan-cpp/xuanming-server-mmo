package persistschema

import (
	"fmt"
	"sort"
	"strings"
)

// Result 是一次比对的结果。Errors 非空时调用方必须让生成失败,且不得写回台账与产物。
type Result struct {
	Ledger  Ledger   // 比对后的台账(只追加)
	Changed bool     // 台账是否需要写回
	Gen     uint32   // 本二进制的世代:台账里最大的世代号,台账为空时为 1
	Errors  []string // 违反可携带性规则(§3.2 R1–R3)或台账与 proto 不一致
	Notes   []string // 不阻断生成、但要让人看见的事项(改名、类型不再可达、疑似字段迁移)
}

// Apply 用当前 proto 的持久字段比对台账,按 §3.1 / §3.2 发号并检查规则。纯函数,不读写文件。
func Apply(old Ledger, s Schema) Result {
	r := Result{Ledger: Ledger{State: old.State}}
	r.Ledger.Entries = append(r.Ledger.Entries, old.Entries...)
	r.Ledger.Retired = append(r.Ledger.Retired, old.Retired...)
	r.Ledger.Seals = append(r.Ledger.Seals, old.Seals...)

	recorded := map[string]Entry{}
	recordedAt := map[string]int{} // 字段身份 → 在 r.Ledger.Entries 里的下标,补记存储分组时原地写
	messagesInLedger := map[string]bool{}
	for i, e := range old.Entries {
		recorded[e.Field.Key()] = e
		recordedAt[e.Field.Key()] = i
		messagesInLedger[e.Field.Message] = true
	}
	groupBackfill := map[string]uint32{}
	retired := map[string]bool{}
	for _, key := range old.Retired {
		retired[key] = true
	}

	baseline := len(old.Entries) == 0
	if baseline && old.State != StateBootstrap {
		r.Errors = append(r.Errors, "the ledger has no field lines but is not state=bootstrap: it may have been deleted or emptied by mistake; restore it from version control instead of rebuilding the baseline")
		return r
	}
	if old.State == StateBootstrap && old.MaxGen() > 1 {
		r.Errors = append(r.Errors, fmt.Sprintf("the ledger is state=bootstrap but already has fields of generation %d: bootstrap only has generation 1, and state must not go back from active to bootstrap", old.MaxGen()))
		return r
	}
	newGen := old.MaxGen() + 1
	if old.State == StateBootstrap {
		newGen = 1
	}

	keys := make([]string, 0, len(s.Fields))
	for key := range s.Fields {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := s.Fields[keys[i]], s.Fields[keys[j]]
		if a.Message != b.Message {
			return a.Message < b.Message
		}
		return a.Number < b.Number
	})

	addedIn := map[string]bool{}
	var added []Entry
	for _, key := range keys {
		cur := s.Fields[key]
		if retired[key] {
			r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) reuses a retired field number; field numbers must not be reused after launch (AGENTS §4.3), use a new number", key, cur.Name))
			continue
		}
		if prev, ok := recorded[key]; ok {
			if prev.Field.Label != cur.Label || prev.Field.Type != cur.Type || prev.Field.Oneof != cur.Oneof {
				r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) definition changed from '%s' to '%s'; a persist field must not change its label, type or oneof membership (R3), "+
					"write reserved and carry the new definition in a new field number", key, cur.Name, describe(prev.Field), describe(cur)))
			}
			if prev.Field.Name != cur.Name {
				r.Notes = append(r.Notes, fmt.Sprintf("%s renamed %s → %s; the wire format is unchanged, the ledger keeps the original name", key, prev.Field.Name, cur.Name))
			}
			// 存储分组:记下之后不得再改。玩家存储按分组拆成多行,加载时只认字段的当前分组(以防两行各有一份时
			// 合并翻倍),所以换组后第一次载入会把旧分组那一行里的这个字段清掉,新分组那一行里还没有,
			// 第一次存盘就把它永久写丢(审计 N1)。换存储位置就是 R4 的字段迁移,只能走 expand / contract。
			switch {
			case prev.Field.HasGroup && !cur.HasGroup:
				r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) storage group option OptionPersistGroup was removed (the ledger records group %d); "+
					"top-level player table fields must declare a group, and a declared group must not change (audit N1)", key, cur.Name, prev.Field.Group))
			case prev.Field.HasGroup && prev.Field.Group != cur.Group:
				r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) storage group changed from %d to %d; after the change the first load clears this field from the old group's row, "+
					"the new group's row does not have it yet, and the first save loses it permanently (audit N1). To move storage, follow R4 expand / contract: add a new field in the new group, "+
					"dual-write old and new for a full release cycle, then switch readers and retire the old field with reserved", key, cur.Name, prev.Field.Group, cur.Group))
			case !prev.Field.HasGroup && cur.HasGroup:
				groupBackfill[key] = cur.Group
			}
			continue
		}
		if !baseline {
			if s.Frozen[cur.Message] && messagesInLedger[cur.Message] {
				r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) is added to frozen type %s; frozen types are rebuilt by handwritten code and do not carry unknown fields, so old writers erase it (R1). "+
					"Put the data in a type that is carried as a whole (item data in ItemComp, mission progress in MissionListComp), "+
					"or first implement runtime carrying for this type and cover it with the round-trip consistency test, then unfreeze it", key, cur.Name, cur.Message))
				continue
			}
			if cur.Oneof != "" && oneofRecorded(old.Entries, cur.Message, cur.Oneof) {
				r.Errors = append(r.Errors, fmt.Sprintf("%s (%s) adds a new member to the existing persist oneof %s.%s; when an old writer sets another member it conflicts with the carried new member (R2). "+
					"Put the field outside the oneof, or follow the breaking change process", key, cur.Name, cur.Message, cur.Oneof))
				continue
			}
		}
		added = append(added, Entry{Gen: newGen, Field: cur})
		addedIn[cur.Message] = true
	}

	retiredIn := map[string]bool{}
	for _, e := range old.Entries {
		key := e.Field.Key()
		if retired[key] {
			continue
		}
		if _, ok := s.Fields[key]; ok {
			continue
		}
		if !s.Reachable[e.Field.Message] {
			r.Notes = append(r.Notes, fmt.Sprintf("%s (%s): its type is no longer reachable from the player tables, the ledger line is kept as is", key, e.Field.Name))
			continue
		}
		if !s.isReserved(e.Field.Message, e.Field.Number) {
			r.Errors = append(r.Errors, fmt.Sprintf("persist field %s (%s) was deleted without reserved %d; field numbers must not be reused after launch, so deleting a field requires reserved (AGENTS §4.3)",
				key, e.Field.Name, e.Field.Number))
			continue
		}
		r.Ledger.Retired = append(r.Ledger.Retired, key)
		retiredIn[e.Field.Message] = true
		r.Changed = true
	}

	// 已封存(已发布)的世代不能再增删字段:同一世代号的两个二进制认识的字段集合必须相同,否则只比世代号的校验
	// 全部失效,旧写方会静默丢掉新列(审计 r2-ps#1、r2-ps#10,设计 §3.1「封存」)。两种成因分开报:
	//   - 台账本身(生成之前)已经违反封存:只能是合并带进来同世代的行,或台账被手改,与本次 proto 改动无关;
	//   - 台账完好、加上本次新增行才违反:新行在 active 下拿的是比任何封存都大的新世代,所以只可能是
	//     引导期还在把新字段并进世代 1。
	// 同一根因会违反它之上的每一条封存,只报世代最低的那条。
	if violations := SealViolations(r.Ledger.Entries, old.Seals); len(violations) > 0 {
		r.Errors = append(r.Errors, sealViolationSummary(violations)+"; the ledger itself already violates its seals, most likely a merge brought in a field line of a sealed generation (or the ledger was edited by hand): "+
			"discard the lines this branch added to the ledger and regenerate on the merged main branch (new fields get a new generation); do not edit the seal lines")
	} else if violations := SealViolations(append(append([]Entry(nil), r.Ledger.Entries...), added...), old.Seals); len(violations) > 0 {
		r.Errors = append(r.Errors, sealViolationSummary(violations)+"; the ledger has been sealed (released), so bootstrap can no longer add fields: "+
			"close bootstrap per docs/ops/release-checklist.md §6.2, change state to active, then regenerate; new fields will get a new generation")
	}

	if len(r.Errors) > 0 {
		return r
	}
	for message := range addedIn {
		if retiredIn[message] {
			r.Notes = append(r.Notes, fmt.Sprintf("%s both deletes and adds fields in the same generation run: a field migration (promote to a column, split, move storage) "+
				"must follow expand / contract (R4), not a direct move", message))
		}
	}
	sort.Strings(r.Notes)
	// 台账里还没记存储分组的旧行(分组选项出现之前写下的)原地补记一次;此后它们和新行一样受换组检查约束。
	if len(groupBackfill) > 0 {
		keys := make([]string, 0, len(groupBackfill))
		for key, group := range groupBackfill {
			entry := &r.Ledger.Entries[recordedAt[key]]
			entry.Field.Group, entry.Field.HasGroup = group, true
			keys = append(keys, key)
		}
		sort.Strings(keys)
		r.Notes = append(r.Notes, fmt.Sprintf("recorded the storage group of %d top-level player table fields for the first time (must not change from now on): %s", len(keys), strings.Join(keys, ", ")))
		r.Changed = true
	}
	if len(added) > 0 {
		r.Ledger.Entries = append(r.Ledger.Entries, added...)
		r.Changed = true
	}
	r.Gen = r.Ledger.MaxGen()
	if r.Gen == 0 {
		r.Gen = 1
	}
	return r
}

func oneofRecorded(entries []Entry, message, oneof string) bool {
	for _, e := range entries {
		if e.Field.Message == message && e.Field.Oneof == oneof {
			return true
		}
	}
	return false
}

func describe(f Field) string {
	s := f.Label + " " + f.Type
	if f.Oneof != "" {
		s += " oneof=" + f.Oneof
	}
	return s
}

// sealViolationSummary 只保留世代最低的那条违反(SealViolations 按封存顺序、也就是世代递增返回),其余计数附在后面。
func sealViolationSummary(violations []string) string {
	if len(violations) == 1 {
		return violations[0]
	}
	return fmt.Sprintf("%s (%d more seal records of higher generations fail for the same reason)", violations[0], len(violations)-1)
}
