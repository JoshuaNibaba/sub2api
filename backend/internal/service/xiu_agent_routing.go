package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/tidwall/gjson"
)

type xiuParentRoutingContextKey struct{}
type xiuParentRouting struct {
	GroupID int64
	Child   string
	Parents []string
}

// Parent affinity is a preference on a cache miss. The scheduler still checks
// account/group/model availability, and writes only the child's own binding.
func (s *GatewayService) WithClaudeCodeParentRouting(ctx context.Context, groupID *int64, parsed *ParsedRequest) context.Context {
	if parsed == nil || parsed.protocol != PlatformAnthropic || parsed.SessionContext == nil {
		return ctx
	}
	sc := parsed.SessionContext
	class := xiuResolveRequestClass(sc.RequestClass, parsed.Body.Bytes(), parsed.Model)
	if class != xiuClassSubagent && class != xiuClassWorkflow && class != xiuClassCompaction {
		return ctx
	}
	// Never infer affinity from an ordinary auxiliary request or arbitrary text.
	if xiuContextValue(sc.AgentID) == "" {
		return ctx
	}
	session := xiuRoutingSession(parsed)
	if parent := gjson.Get(gjson.GetBytes(parsed.Body.Bytes(), "metadata.user_id").String(), "parent_session_id"); parent.Type == gjson.String && xiuContextValue(parent.String()) != "" {
		session = parent.String()
	}
	if session == "" {
		return ctx
	}
	parent := xiuParentRouting{GroupID: derefGroupID(groupID), Child: xiuExplicitRoutingKey(parsed)}
	parentAgent := xiuContextValue(sc.ParentAgentID)
	if class == xiuClassCompaction {
		parentAgent = xiuContextValue(sc.AgentID)
	}
	if parentAgent != "" {
		for _, parentClass := range []xiuRequestClass{xiuClassSubagent, xiuClassWorkflow} {
			parent.Parents = append(parent.Parents, xiuScopedRoutingKey(sc, session, parentClass, parentAgent))
		}
	}
	parent.Parents = append(parent.Parents, xiuScopedRoutingKey(sc, session, xiuClassMain, ""))
	return context.WithValue(ctx, xiuParentRoutingContextKey{}, parent)
}

func (s *GatewayService) xiuCachedRoutingAccountID(ctx context.Context, groupID *int64, key string) (int64, error) {
	if s.cache == nil || key == "" {
		return 0, ErrStickySessionNotFound
	}
	id, err := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), key)
	if id > 0 || (err != nil && !errors.Is(err, ErrStickySessionNotFound)) {
		return id, err
	}
	parent, _ := ctx.Value(xiuParentRoutingContextKey{}).(xiuParentRouting)
	if parent.GroupID != derefGroupID(groupID) || parent.Child != key {
		return id, err
	}
	for _, parentKey := range parent.Parents {
		if parentKey == key {
			continue
		}
		parentID, parentErr := s.cache.GetSessionAccountID(ctx, derefGroupID(groupID), parentKey)
		if parentErr == nil && parentID > 0 {
			return parentID, nil
		}
		if parentErr != nil && !errors.Is(parentErr, ErrStickySessionNotFound) {
			return 0, parentErr
		}
	}
	return id, err
}

func xiuRoutingSession(parsed *ParsedRequest) string {
	if uid := ParseMetadataUserID(parsed.MetadataUserID); uid != nil && uid.SessionID != "" {
		return uid.SessionID
	}
	if parsed.SessionContext != nil {
		return parsed.SessionContext.SessionID
	}
	return ""
}

func xiuScopedRoutingKey(sc *SessionContext, session string, class xiuRequestClass, agentID string) string {
	if sc != nil && sc.APIKeyID > 0 {
		session = generateUUIDFromSeed(fmt.Sprintf("xiu-route-v2|%d|%d|%s", sc.UserID, sc.APIKeyID, session))
	}
	if class != xiuClassMain {
		session = fmt.Sprintf("aux:%d:%s", class, session)
	}
	if agentID = xiuContextValue(agentID); agentID != "" {
		return session + ":agent:" + generateUUIDFromSeed("xiu-route-agent-v1|"+agentID)
	}
	return session
}
