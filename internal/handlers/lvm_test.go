package handlers

import "testing"

// TestCanonicalLvDev LVM 设备路径归一化:
// mount 给 /dev/mapper/centos-root, lvs -o lv_path 给 /dev/centos/root,
// 不归一则 LV 的挂载点永远匹配不上(页面始终为空)。
func TestCanonicalLvDev(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/dev/mapper/centos-root", "/dev/centos/root"},
		{"/dev/mapper/centos-home", "/dev/centos/home"},
		{"/dev/mapper/vg0-lv--data", "/dev/vg0/lv-data"},   // 名字里的 '-' 转义为 '--'
		{"/dev/mapper/vg--x-lv--y", "/dev/vg-x/lv-y"},      // vg 与 lv 都含转义
		{"/dev/centos/root", "/dev/centos/root"},           // 已是规范形态, 原样返回
		{"/dev/sda1", "/dev/sda1"},                         // 非 mapper 路径不动
		{"/dev/mapper/nohyphen", "/dev/mapper/nohyphen"},   // 无 '-' 无法拆分, 原样返回
	}
	for _, c := range cases {
		if got := canonicalLvDev(c.in); got != c.want {
			t.Errorf("canonicalLvDev(%q) = %q, 期望 %q", c.in, got, c.want)
		}
	}
}
