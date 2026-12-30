package server

import (
	"context"
	"errors"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// SlackAppToken opens the Slack app-level token (vault slack.app_token) for Socket Mode.
func (s *Server) SlackAppToken(ctx context.Context) (string, error) {
	tok, err := s.logSecret(ctx, logSecretSlackApp)
	if errors.Is(err, store.ErrNotFound) {
		return "", errors.New("not set (dbactl log secret set " + logSecretSlackApp + ")")
	}
	return tok, err
}

// SlackChoice changes the rule of an alert's env and kind as chosen under its Slack message
// (DESIGN 9.7) and returns the reply for its thread. Anyone in the channel may choose; the audit
// log names the Slack user.
func (s *Server) SlackChoice(ctx context.Context, c notify.Choice) string {
	k, ok := kindByKey(c.Kind)
	rule := api.AlertRule{Env: c.Env, Kind: c.Kind}
	if !ok || rule.Check(knownKind) != nil {
		s.log.Warn("slack choice for an unknown alert kind", "env", c.Env, "kind", c.Kind, "user", c.UserID)
		return "이 알림 종류는 이제 없습니다. 바꾸지 않았습니다."
	}
	rules, err := s.store.ListAlertRules(ctx)
	if err != nil {
		s.log.Error("slack choice: rules not read", "err", err, "user", c.UserID)
		return "설정을 읽지 못해 바꾸지 않았습니다. 웹 얼럿설정에서 바꾸세요."
	}
	m := make(map[[2]string]api.AlertRule, len(rules))
	for _, r := range rules {
		m[[2]string{r.Env, r.Kind}] = r
	}
	// a choice changes one thing: turning off keeps the grouping time, and the other way round
	rule.Enabled, rule.RepeatSec = policyOf(m, c.Env, c.Kind).Enabled, m[[2]string{c.Env, c.Kind}].RepeatSec
	if c.Off {
		rule.Enabled = false
	} else {
		sec := int(c.Repeat / time.Second)
		rule.RepeatSec = &sec
	}
	extra := map[string]any{"via": "slack", "slack_user": c.User}
	if c.AlertID != 0 {
		extra["alert_id"] = c.AlertID
	}
	if err := s.putAlertRule(ctx, "slack:"+c.UserID, rule, extra); err != nil {
		s.log.Error("slack choice: rule not stored", "err", err, "env", c.Env, "kind", c.Kind, "user", c.UserID)
		return "저장하지 못해 바꾸지 않았습니다. 웹 얼럿설정에서 바꾸세요."
	}
	if c.Off {
		_, body := notify.Sprintf("이 종류의 알림을 껐습니다.\n종류: %s (%s)\nenv: %s\n바꾼 사람: %s\n조치: 다시 켜려면 웹 얼럿설정이나 dbactl alert rule을 쓰세요", k.Title, k.Key, c.Env, c.User)
		return body
	}
	_, body := notify.Sprintf("이 종류의 반복 묶기를 바꿨습니다.\n종류: %s (%s)\nenv: %s\n반복 묶기: %s\n바꾼 사람: %s", k.Title, k.Key, c.Env, repeatLabel(c.Repeat), c.User)
	if !rule.Enabled {
		body += "\n참고: 이 종류는 지금 꺼져 있어 보내지 않습니다"
	}
	return body
}
