package steps

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	localNetworkFile           = "/etc/netplan/60-megapolos-lan.yaml"
	localNetworkMarker         = "# Managed by Megapolos installer"
	localNetworkMarkerContains = "Managed by Megapolos"
)

// NormalizeLocalCidr нормализует локальный адрес ноды. Если маска не указана,
// по умолчанию предполагается /24. Возвращает CIDR и IP-часть.
func NormalizeLocalCidr(raw string) (cidr, ip string, err error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", "", nil
	}
	if !strings.Contains(v, "/") {
		v += "/24"
	}
	parsedIP, ipnet, err := net.ParseCIDR(v)
	if err != nil {
		return "", "", fmt.Errorf("некорректный локальный CIDR %q: %w", raw, err)
	}
	if parsedIP.To4() == nil || ipnet.IP.To4() == nil {
		return "", "", fmt.Errorf("локальный адрес %q должен быть IPv4", raw)
	}
	if parsedIP.IsLoopback() || parsedIP.IsMulticast() || parsedIP.IsUnspecified() {
		return "", "", fmt.Errorf("локальный адрес %q недопустим (loopback/multicast/unspecified)", raw)
	}
	ip4 := parsedIP.To4()
	net4 := ipnet.IP.To4()
	if ip4.Equal(net4) {
		return "", "", fmt.Errorf("локальный адрес %q является адресом сети", raw)
	}
	mask := ipnet.Mask
	if len(mask) == 16 {
		mask = mask[12:]
	}
	broadcast := make(net.IP, 4)
	for i := 0; i < 4; i++ {
		broadcast[i] = net4[i] | ^mask[i]
	}
	if ip4.Equal(broadcast) {
		return "", "", fmt.Errorf("локальный адрес %q является broadcast-адресом сети", raw)
	}
	ones, bits := ipnet.Mask.Size()
	if bits != 32 || ones < 1 || ones > 32 {
		return "", "", fmt.Errorf("некорректная маска локальной сети %q", raw)
	}
	return parsedIP.String() + "/" + strconv.Itoa(ones), parsedIP.String(), nil
}

// RenderLocalNetworkNetplan — содержимое /etc/netplan/60-megapolos-lan.yaml.
func RenderLocalNetworkNetplan(iface, cidr, marker string) string {
	if strings.TrimSpace(marker) == "" {
		marker = localNetworkMarker
	}
	return fmt.Sprintf(`%s
network:
  version: 2
  ethernets:
    %s:
      addresses:
        - %s
      optional: true
`, marker, iface, cidr)
}

func isManagedLocalNetplan(content string) bool {
	return strings.Contains(content, localNetworkMarkerContains)
}

// parseLocalNetplanFile извлекает имя интерфейса и адрес из нашего netplan.
func parseLocalNetplanFile(content string) (iface, cidr string) {
	lines := strings.Split(content, "\n")
	inEthernets := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if trim == "ethernets:" {
			inEthernets = true
			continue
		}
		if inEthernets && indent == 4 && strings.HasSuffix(trim, ":") {
			iface = strings.TrimSuffix(trim, ":")
			// ищем addresses ниже
			for j := i + 1; j < len(lines); j++ {
				l := strings.TrimSpace(lines[j])
				if strings.HasPrefix(l, "addresses:") {
					for k := j + 1; k < len(lines); k++ {
						item := strings.TrimSpace(lines[k])
						if strings.HasPrefix(item, "- ") {
							cidr = strings.TrimSpace(strings.TrimPrefix(item, "- "))
							return iface, cidr
						}
						if item != "" && !strings.HasPrefix(item, "#") {
							break
						}
					}
				}
			}
		}
	}
	return iface, cidr
}

func interfaceHasIP(c *Ctx, iface, ip string) bool {
	if iface == "" || ip == "" {
		return false
	}
	s, err := out(c, fmt.Sprintf(
		"ip -o -4 addr show dev %s 2>/dev/null | awk -v ip=%s '{split($4,a,\"/\"); if (a[1]==ip) print 1}'",
		iface, shellQuote(ip)))
	return err == nil && strings.TrimSpace(s) != ""
}

func interfaceHasAnyIP(c *Ctx, iface string) bool {
	s, err := out(c, fmt.Sprintf("ip -o -4 addr show dev %s 2>/dev/null || true", iface))
	return err == nil && strings.Contains(s, " inet ")
}

// detectLocalInterface — выбрать интерфейс для локального адреса:
//   - явный интерфейс, если задан;
//   - интерфейс, на котором IP уже настроен;
//   - единственный свободный физический ethernet (кроме default-маршрута).
func detectLocalInterface(c *Ctx, ip, explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" && explicit != "auto" {
		if !sysPathExists("/sys/class/net/" + explicit) {
			return "", fmt.Errorf("интерфейс %s не найден", explicit)
		}
		return explicit, nil
	}
	// 1. IP уже настроен на каком-то интерфейсе?
	if s, err := out(c, "ip -o -4 addr show 2>/dev/null || true"); err == nil {
		for _, line := range strings.Split(s, "\n") {
			fields := strings.Fields(line)
			if len(fields) < 4 {
				continue
			}
			iface := strings.TrimSuffix(fields[1], ":")
			addr := strings.Split(fields[3], "/")[0]
			if addr == ip && iface != "" {
				return iface, nil
			}
		}
	}
	// 2. default-маршрут исключаем
	defaultIface := ""
	if s, err := out(c, "ip -4 route show default 2>/dev/null || true"); err == nil {
		fields := strings.Fields(s)
		for i, f := range fields {
			if f == "dev" && i+1 < len(fields) {
				defaultIface = fields[i+1]
				break
			}
		}
	}
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return "", fmt.Errorf("не удалось прочитать /sys/class/net: %w", err)
	}
	var candidates []string
	for _, e := range entries {
		name := e.Name()
		if name == "lo" || name == defaultIface {
			continue
		}
		if strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "br-") ||
			strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "vxlan") ||
			strings.HasPrefix(name, "tun") || strings.HasPrefix(name, "wg") {
			continue
		}
		// только физические устройства (есть /device)
		if !sysPathExists("/sys/class/net/" + name + "/device") {
			continue
		}
		if interfaceHasAnyIP(c, name) {
			continue
		}
		candidates = append(candidates, name)
	}
	switch len(candidates) {
	case 1:
		return candidates[0], nil
	case 0:
		return "", fmt.Errorf("не найден свободный физический ethernet-интерфейс для локальной сети; укажите --network-local-interface")
	default:
		return "", fmt.Errorf("несколько свободных интерфейсов (%s) — укажите --network-local-interface явно", strings.Join(candidates, ", "))
	}
}

func sysPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func cidrNetsOverlap(a, b *net.IPNet) bool {
	if a == nil || b == nil {
		return false
	}
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// validateLocalNetworkConflicts проверяет, что локальная подсеть не пересекается
// с контейнерными/зарезервированными подсетями Megapolos.
func validateLocalNetworkConflicts(c *Ctx, cidr string) error {
	_, localNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return err
	}
	var container []string
	if strings.TrimSpace(c.O.NetworkPool) != "" {
		container = append(container, strings.TrimSpace(c.O.NetworkPool))
	} else {
		container = append(container, "172.20.0.0/16")
	}
	reserved := c.O.NetworkReserved
	if len(reserved) == 0 {
		reserved = []string{"172.17.0.0/16", "172.18.0.0/16", "172.19.0.0/16"}
	}
	for _, raw := range append(container, reserved...) {
		_, n, err := net.ParseCIDR(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		if cidrNetsOverlap(localNet, n) {
			return fmt.Errorf("локальная подсеть %s пересекается с подсетью Megapolos %s", cidr, raw)
		}
	}
	return nil
}

func backupLocalNetplan(c *Ctx, w io.Writer, content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	dir := "/var/lib/megapolos/backups"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	path := filepath.Join(dir, fmt.Sprintf("60-megapolos-lan.%s.yaml", time.Now().Format("20060102-150405")))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return ""
	}
	fmt.Fprintf(w, "бэкап netplan: %s\n", path)
	return path
}

func rollbackLocalNetplan(c *Ctx, w io.Writer, backupPath string) {
	if backupPath != "" {
		if b, err := os.ReadFile(backupPath); err == nil {
			_ = os.WriteFile(localNetworkFile, b, 0o600)
		}
	} else {
		_ = os.Remove(localNetworkFile)
	}
	shTolerant(c, w, "netplan generate")
	shTolerant(c, w, "netplan apply")
}

// networkLocalStep — настройка локального сетевого интерфейса хоста через netplan.
func networkLocalStep() Step {
	return StepFunc{
		N: "network:local", D: []string{"base"},
		DetectF: func(c *Ctx) (bool, string) {
			if !c.O.ManageLocalNetwork || strings.TrimSpace(c.O.NetworkLocalCidr) == "" {
				return true, "автонастройка локальной сети отключена"
			}
			cidr, ip, err := NormalizeLocalCidr(c.O.NetworkLocalCidr)
			if err != nil {
				return false, err.Error()
			}
			iface, err := detectLocalInterface(c, ip, c.O.NetworkLocalInterface)
			if err != nil {
				return false, err.Error()
			}
			if !interfaceHasIP(c, iface, ip) {
				return false, ""
			}
			want := RenderLocalNetworkNetplan(iface, cidr, localNetworkMarker)
			b, err := os.ReadFile(localNetworkFile)
			if err != nil {
				// IP настроен другим способом — не вмешиваемся
				return true, "IP уже настроен другим конфигом (" + iface + ")"
			}
			if !isManagedLocalNetplan(string(b)) {
				return true, "IP уже настроен, netplan-файл ручной — не трогаю"
			}
			if strings.TrimSpace(string(b)) == strings.TrimSpace(want) {
				return true, fmt.Sprintf("локальная сеть настроена: %s на %s", cidr, iface)
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if !c.O.ManageLocalNetwork || strings.TrimSpace(c.O.NetworkLocalCidr) == "" {
				return nil
			}
			cidr, ip, err := NormalizeLocalCidr(c.O.NetworkLocalCidr)
			if err != nil {
				return err
			}
			if err := validateLocalNetworkConflicts(c, cidr); err != nil {
				return err
			}
			if !outOK(c, "command -v netplan >/dev/null 2>&1") {
				return fmt.Errorf("netplan не найден — настройка локальной сети поддерживается только на системах с netplan")
			}
			iface, err := detectLocalInterface(c, ip, c.O.NetworkLocalInterface)
			if err != nil {
				return err
			}
			want := RenderLocalNetworkNetplan(iface, cidr, localNetworkMarker)
			cur, readErr := os.ReadFile(localNetworkFile)
			exists := readErr == nil
			curStr := string(cur)
			ipPresent := interfaceHasIP(c, iface, ip)
			if !ipPresent && exists && !isManagedLocalNetplan(curStr) {
				return fmt.Errorf("файл %s уже существует и создан не Megapolos — не перезаписываю", localNetworkFile)
			}
			if ipPresent && exists && !isManagedLocalNetplan(curStr) {
				fmt.Fprintf(w, "IP %s уже настроен на %s (ручной netplan) — не трогаю\n", ip, iface)
				return nil
			}
			if ipPresent && !exists {
				fmt.Fprintf(w, "IP %s уже настроен на %s другим конфигом — netplan не трогаю\n", ip, iface)
				return nil
			}
			if ipPresent && strings.TrimSpace(curStr) == strings.TrimSpace(want) {
				fmt.Fprintf(w, "локальная сеть уже настроена: %s на %s\n", cidr, iface)
				return nil
			}
			backupPath := ""
			if exists {
				backupPath = backupLocalNetplan(c, w, curStr)
			}
			if err := os.MkdirAll(filepath.Dir(localNetworkFile), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(localNetworkFile, []byte(want), 0o600); err != nil {
				return err
			}
			fmt.Fprintf(w, "записан %s (%s на %s)\n", localNetworkFile, cidr, iface)
			if err := sh(c, w, "netplan generate"); err != nil {
				rollbackLocalNetplan(c, w, backupPath)
				return fmt.Errorf("netplan generate: %w", err)
			}
			if err := sh(c, w, "netplan apply"); err != nil {
				rollbackLocalNetplan(c, w, backupPath)
				return fmt.Errorf("netplan apply: %w", err)
			}
			time.Sleep(1 * time.Second)
			if !interfaceHasIP(c, iface, ip) {
				rollbackLocalNetplan(c, w, backupPath)
				return fmt.Errorf("после netplan apply адрес %s не появился на интерфейсе %s", cidr, iface)
			}
			fmt.Fprintf(w, "локальная сеть настроена: %s на %s\n", cidr, iface)
			return nil
		},
	}
}

// doctorLocalNetworkState — диагностика локального netplan.
func doctorLocalNetworkState(c *Ctx, w io.Writer) int {
	b, err := os.ReadFile(localNetworkFile)
	if err != nil {
		if c.O.ManageLocalNetwork && strings.TrimSpace(c.O.NetworkLocalCidr) != "" {
			fmt.Fprintf(w, "  ✗ локальная сеть: %s отсутствует (ожидался %s)\n", localNetworkFile, c.O.NetworkLocalCidr)
			return 1
		}
		fmt.Fprintln(w, "  — локальная сеть: netplan Megapolos отсутствует")
		return 0
	}
	content := string(b)
	if !isManagedLocalNetplan(content) {
		iface, cidr := parseLocalNetplanFile(content)
		fmt.Fprintf(w, "  ! локальная сеть: %s — ручной файл (не управляется Megapolos; wipe его не удалит)", localNetworkFile)
		if iface != "" && cidr != "" {
			ip := strings.Split(cidr, "/")[0]
			if interfaceHasIP(c, iface, ip) {
				fmt.Fprintf(w, "    адрес %s на %s активен\n", cidr, iface)
			} else {
				fmt.Fprintf(w, "    внимание: адрес %s на %s не активен\n", cidr, iface)
			}
		}
		return 0
	}
	iface, cidr := parseLocalNetplanFile(content)
	if iface == "" || cidr == "" {
		fmt.Fprintf(w, "  ✗ локальная сеть: не удалось разобрать %s\n", localNetworkFile)
		return 1
	}
	ip := strings.Split(cidr, "/")[0]
	if !interfaceHasIP(c, iface, ip) {
		fmt.Fprintf(w, "  ✗ локальная сеть: %s не настроен на интерфейсе %s\n", cidr, iface)
		return 1
	}
	fmt.Fprintf(w, "  ✓ локальная сеть: %s на %s (%s)\n", cidr, iface, localNetworkFile)
	return 0
}
