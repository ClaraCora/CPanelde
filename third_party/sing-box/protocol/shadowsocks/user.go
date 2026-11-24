package shadowsocks

import (
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common"
)

func (h *MultiInbound) UpdateUsersByOptions(users []option.ShadowsocksUser) error {
	return h.service.UpdateUsersWithPasswords(common.MapIndexed(users, func(index int, user option.ShadowsocksUser) adapter.InboundUser {
		return adapter.InboundUser{Index: index, Name: user.Name}
	}), common.Map(users, func(user option.ShadowsocksUser) string {
		return user.Password
	}))
}
