package network

import (
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// Network domain error catalog registered into httputil so localized responses
// match Accept-Language across en, zh-Hans, and zh-Hant.
func init() {
	httputil.RegisterMessages(map[string]map[string]string{
		"TOKEN_REQUIRED": {
			"en":      "Authentication or valid confirmation token required",
			"zh-Hans": "需要登录会话或有效的确认令牌",
			"zh-Hant": "需要登入工作階段或有效的確認權杖",
		},
		"SYSTEM_NETWORK_PERMISSION_DENIED": {
			"en":      "Insufficient permissions: CAP_NET_ADMIN or root required",
			"zh-Hans": "权限不足：需要 CAP_NET_ADMIN 或 root 权限",
			"zh-Hant": "權限不足：需要 CAP_NET_ADMIN 或 root 權限",
		},
		"INVALID_MODE": {
			"en":      "Mode must be 'dhcp' or 'static'",
			"zh-Hans": "模式必须是 'dhcp' 或 'static'",
			"zh-Hant": "模式必須是 'dhcp' 或 'static'",
		},
		"INTERFACE_NOT_FOUND": {
			"en":      "Network interface not found",
			"zh-Hans": "未找到指定的网络接口",
			"zh-Hant": "找不到指定的網路介面",
		},
		"DEFAULT_GATEWAY_CONFLICT": {
			"en":      "Another interface is already configured as the default gateway",
			"zh-Hans": "已有其他网络接口被设置为默认网关",
			"zh-Hant": "已有其他網路介面被設定為預設閘道",
		},
		"TRANSACTION_IN_PROGRESS": {
			"en":      "A network configuration transaction is already in progress",
			"zh-Hans": "当前已有正在进行的网络配置事务",
			"zh-Hant": "目前已有正在進行的網路設定交易",
		},
		"APPLY_IN_PROGRESS": {
			"en":      "Network configuration is still being applied",
			"zh-Hans": "网络配置仍在下发中，请稍后重试",
			"zh-Hant": "網路設定仍在套用中，請稍後重試",
		},
		"INVALID_IP_ADDRESS": {
			"en":      "A valid non-loopback IPv4 address is required",
			"zh-Hans": "请输入有效的 IPv4 地址",
			"zh-Hant": "請輸入有效的 IPv4 位址",
		},
		"INVALID_SUBNET_MASK": {
			"en":      "A valid IPv4 subnet mask is required",
			"zh-Hans": "请输入有效的 IPv4 子网掩码",
			"zh-Hant": "請輸入有效的 IPv4 子網路遮罩",
		},
		"INVALID_GATEWAY": {
			"en":      "Gateway must be a valid IPv4 address",
			"zh-Hans": "网关必须是有效的 IPv4 地址",
			"zh-Hant": "閘道必須是有效的 IPv4 位址",
		},
		"GATEWAY_OUT_OF_SUBNET": {
			"en":      "Gateway does not belong to the specified subnet",
			"zh-Hans": "网关地址不在所配置的子网内",
			"zh-Hant": "閘道位址不在所設定的子網路內",
		},
		"INVALID_DNS": {
			"en":      "Invalid DNS IPv4 address",
			"zh-Hans": "DNS 地址必须是有效的 IPv4 地址",
			"zh-Hant": "DNS 位址必須是有效的 IPv4 位址",
		},
		"NO_PENDING_TRANSACTION": {
			"en":      "No pending network transaction",
			"zh-Hans": "当前没有待确认的网络配置事务",
			"zh-Hant": "目前沒有待確認的網路設定交易",
		},
		"INVALID_CONFIRM_TOKEN": {
			"en":      "Confirmation token is invalid",
			"zh-Hans": "确认令牌无效",
			"zh-Hant": "確認權杖無效",
		},
		"INVALID_TARGET": {
			"en":      "Invalid ping target host or IP address",
			"zh-Hans": "目标主机或 IP 地址格式无效",
			"zh-Hant": "目標主機或 IP 位址格式無效",
		},
	})
}
