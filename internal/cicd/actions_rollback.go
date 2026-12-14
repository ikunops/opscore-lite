package cicd

import "fmt"

// 给"会改变线上状态"的已有动作补补偿命令。
// 单独放这里是为了不改动作注册表主体, 降低插入错位风险。
func init() {
	if spec, ok := actionRegistry["nginx.bgswitch"]; ok {
		spec.Rollback = func(p map[string]string) (string, error) {
			if err := required(p, "CONF", "MARKER", "ROOT_BLUE", "ROOT_GREEN", "MODE"); err != nil {
				return "", err
			}
			old := p["ROOT_BLUE"]
			if p["MODE"] == "blue" {
				old = p["ROOT_GREEN"]
			}
			return fmt.Sprintf("sed -i -E '/%s/,+1s#root [^;]*;#root %s;#' %s && nginx -t >/dev/null && nginx -s reload && echo 已回切: %s",
				p["MARKER"], shq(old), shq(p["CONF"]), p["MODE"]), nil
		}
		actionRegistry["nginx.bgswitch"] = spec
	}
	if spec, ok := actionRegistry["nginx.canary"]; ok {
		spec.Rollback = func(p map[string]string) (string, error) {
			if err := required(p, "CONF", "PORT_BLUE", "PORT_GREEN"); err != nil {
				return "", err
			}
			return fmt.Sprintf("sed -i -E -e 's#.*127.0.0.1:%s[ ;].*#server 127.0.0.1:%s weight=100;#' -e 's#.*127.0.0.1:%s[ ;].*#server 127.0.0.1:%s down;#' %s && nginx -t >/dev/null && nginx -s reload && echo 金丝雀已回切: 蓝 100%%",
				shq(p["PORT_BLUE"]), shq(p["PORT_BLUE"]), shq(p["PORT_GREEN"]), shq(p["PORT_GREEN"]), shq(p["CONF"])), nil
		}
		actionRegistry["nginx.canary"] = spec
	}
}

// CompileRollback 编译动作的补偿命令; 无补偿动作返回空串。
func CompileRollback(actionType string, params map[string]string) (string, error) {
	spec, ok := actionRegistry[actionType]
	if !ok {
		return "", fmt.Errorf("未知动作类型: %s", actionType)
	}
	if spec.Rollback == nil {
		return "", nil
	}
	return spec.Rollback(params)
}
