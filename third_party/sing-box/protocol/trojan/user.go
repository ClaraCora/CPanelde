package trojan

import (
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *Inbound) UpdateUsers(users []option.TrojanUser) error {
	return h.service.UpdateUsers(common.MapIndexed(users, func(index int, u option.TrojanUser) adapter.InboundUser {
		return adapter.InboundUser{Index: index, Name: u.Name}
	}), common.Map(users, func(it option.TrojanUser) string {
		return it.Password
	}))
}
