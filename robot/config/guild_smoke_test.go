package config

import (
	"slices"
	"testing"
)

func TestGuildSmokeConfigAccounts(t *testing.T) {
	c := GuildSmokeConfig{ZoneA: 1, Activities: true, War: true}
	if err := c.validate(); err != nil {
		t.Fatalf("不填账号时用缺省账号,应通过: %v", err)
	}
	accounts := slices.Concat(c.ActivityAccounts, c.WarAccounts)
	slices.Sort(accounts)
	if len(slices.Compact(accounts)) != guildActivityAccountCount+guildWarAccountCount {
		t.Fatalf("两段的缺省账号要互不相同: %v 与 %v", c.ActivityAccounts, c.WarAccounts)
	}
	for name, accounts := range map[string][]string{
		"少一个": {"robot_1"},
		"多一个": {"robot_1", "robot_2", "robot_3"},
		"有空的": {"robot_1", ""},
		"重复":  {"robot_1", "robot_1"},
	} {
		c := GuildSmokeConfig{ZoneA: 1, War: true, WarAccounts: accounts}
		if err := c.validate(); err == nil {
			t.Errorf("war_accounts %s: 应拒绝", name)
		}
	}
}
