package vmess

import (
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *Inbound) UpdateUsers(users []option.VMessUser) error {
	h.usersMu.Lock()
	defer h.usersMu.Unlock()
	return h.updateUsersLocked(users)
}

func (h *Inbound) updateUsersLocked(users []option.VMessUser) error {
	err := h.service.UpdateUsers(common.MapIndexed(users, func(index int, u option.VMessUser) adapter.InboundUser {
		return adapter.InboundUser{Index: index, Name: u.Name}
	}), common.Map(users, func(it option.VMessUser) string {
		return it.UUID
	}), common.Map(users, func(it option.VMessUser) int {
		return it.AlterId
	}))
	if err == nil {
		h.users = append([]option.VMessUser(nil), users...)
	}
	return err
}

func (h *Inbound) DelUsers(uuids []string) error {
	h.usersMu.Lock()
	defer h.usersMu.Unlock()
	toDelete := make(map[string]struct{})
	for _, uuid := range uuids {
		toDelete[uuid] = struct{}{}
	}
	remaining := make([]option.VMessUser, 0)
	for _, user := range h.users {
		if _, found := toDelete[user.UUID]; !found {
			remaining = append(remaining, user)
		}
	}
	return h.updateUsersLocked(remaining)
}
