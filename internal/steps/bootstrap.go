package steps

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"megapolos/installer/internal/sys"
)

// =============================================================================
// bootstrap — платформенная оркестрация через GraphQL API core
// (замена вызова ts-node install.ts: та же семантика, но без node-зависимости
// и с параллелизмом: цепочка ноды ∥ DBMS/preset).
//
// Цепочка (как install.ts): нода → INIT → PREPARE FOR CORE → INSTALL REGISTRY
// → DBMS + системное приложение → (опц.) деплой GUI-приложения.
// Контракт — GraphQL-мутации, которыми пользуется GUI платформы
// (initNode/prepareNodeForCore/installRegistryToNode и др.) — самая стабильная
// поверхность core (резолверы месяцами не меняются).
// =============================================================================

// dockerImages — образы, нужные платформе и сборке приложений оффлайн:
// registry (системный registry), nginx (контейнер ноды ingress),
// httpd:2 (htpasswd для registry), node:18 + busybox:1.35 (FROM в Dockerfile'ах).
var dockerImages = []string{"registry:2", "nginx:latest", "httpd:2", "node:18", "busybox:1.35"}

func imageTarName(image string) string {
	return strings.NewReplacer(":", "-", "/", "-").Replace(image) + ".tar.gz"
}

// dockerImagesStep: предзакладка docker-образов.
// Онлайн — docker pull; оффлайн — docker load из бандла (bundle/docker/).
func dockerImagesStep() Step {
	has := func(c *Ctx, img string) bool {
		return outOK(c, "docker image inspect "+img+" >/dev/null 2>&1")
	}
	return StepFunc{
		N: "docker-images", D: []string{"packages"},
		DetectF: func(c *Ctx) (bool, string) {
			for _, img := range dockerImages {
				if !has(c, img) {
					return false, ""
				}
			}
			return true, "все образы на месте (" + strings.Join(dockerImages, ", ") + ")"
		},
		RunF: func(c *Ctx, w io.Writer) error {
			for _, img := range dockerImages {
				if has(c, img) {
					fmt.Fprintf(w, "%s: уже есть\n", img)
					continue
				}
				tar := filepath.Join(c.O.BundleDir, "docker", imageTarName(img))
				if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, tar) {
					if err := sh(c, w, "zcat "+tar+" | docker load"); err != nil {
						return err
					}
					continue
				}
				if err := sh(c, w, "docker pull "+img); err != nil {
					return fmt.Errorf("docker pull %s: %w", img, err)
				}
			}
			return nil
		},
	}
}

// swarmStep: docker swarm init (нужен платформе для деплоя приложений/registry).
func swarmStep() Step {
	return StepFunc{
		N: "swarm", D: []string{"packages"},
		DetectF: func(c *Ctx) (bool, string) {
			if s, _ := out(c, "docker info --format '{{.Swarm.LocalNodeState}}' 2>/dev/null"); s == "active" {
				return true, "swarm уже активен"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			// advertise-addr: IP исходящего интерфейса; оффлайн — первый адрес хоста
			return sh(c, w, `IP=$(ip -4 route get 1.1.1.1 2>/dev/null | sed -n 's/.* src \([0-9.]*\).*/\1/p')
[ -z "$IP" ] && IP=$(hostname -I 2>/dev/null | awk '{print $1}')
docker swarm init ${IP:+--advertise-addr "$IP"}`)
		},
	}
}

// ---------------------------------------------------------------------------

// gql — вызов GraphQL с ожиданием API (ретрай сетевых ошибок, до ~2 мин).
func gql(c *Ctx, w io.Writer, query string, vars map[string]any) (json.RawMessage, error) {
	return apiQueryWait(c, w, c.O.Token, query, vars)
}

// ensureBaseDomain — get-or-create базового домена (isBaseDomain=true) для
// BaseDomain и возврат его id. Нужен до createConfiguration: ядро
// (без-docker-swarm) требует rootDomain, а шаг base-domain идёт позже bootstrap.
// Если BaseDomain пуст — возвращает "" (ядро применит свой дефолт).
func ensureBaseDomain(c *Ctx, w io.Writer) (string, error) {
	if c.O.BaseDomain == "" {
		return "", nil
	}
	data, err := gql(c, w, "{ getAllDomain { id name isBaseDomain } }", nil)
	if err != nil {
		return "", fmt.Errorf("getAllDomain: %w", err)
	}
	var parsed struct {
		GetAllDomain []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			IsBaseDomain bool   `json:"isBaseDomain"`
		} `json:"getAllDomain"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	for _, d := range parsed.GetAllDomain {
		if d.Name == c.O.BaseDomain && d.IsBaseDomain {
			return d.ID, nil
		}
	}
	res, err := gql(c, w, "mutation CreateDomain($values: DomainInput!) { createDomain(values: $values) { id name isBaseDomain } }",
		map[string]any{"values": map[string]any{
			"name":         c.O.BaseDomain,
			"isBaseDomain": true,
			"scope":        domainScopeForBase(c.O.BaseDomain),
			"kind":         "root",
			"isPublic":     !isLocalBaseDomain(c.O.BaseDomain),
		}})
	if err != nil {
		return "", fmt.Errorf("createDomain: %w", err)
	}
	var created struct {
		CreateDomain struct {
			ID string `json:"id"`
		} `json:"createDomain"`
	}
	if err := json.Unmarshal(res, &created); err != nil {
		return "", err
	}
	if created.CreateDomain.ID != "" {
		fmt.Fprintf(w, "базовый домен %s подготовлен для rootDomain конфигурации\n", c.O.BaseDomain)
	}
	return created.CreateDomain.ID, nil
}

// waitNodeRunning — ждём lifeStatus 'running': стадии (init/prepare/registry)
// запускают ansible в фоне и сразу возвращаются. Как install.ts: сначала пауза,
// чтобы не поймать прошлый 'running', затем polling до ~7.5 мин.
func waitNodeRunning(c *Ctx, w io.Writer, nodeID, label string, done func() bool) error {
	// ждём старта ansible (нода уходит в updating); иначе поймаем прошлый 'running'
	// и ложно решим, что стадия прошла (так маскировался сбой коллекций на jammy).
	// Некоторые стадии (install-registry -> SystemAppService.syncRegistry)
	// выполняются синхронно и не переводят ноду в updating — для них достаточно
	// появившегося артефакта стадии.
	seenUpdating := false
	for i := 0; i < 20; i++ {
		data, err := apiQuery(c, c.O.Token, "query($id: String!) { getNode(id: $id) { lifeStatus } }",
			map[string]any{"id": nodeID})
		if err == nil && strings.Contains(string(data), `"updating"`) {
			seenUpdating = true
			break
		}
		if done != nil && done() {
			fmt.Fprintf(w, "%s: стадия завершилась синхронно (артефакт на месте)\n", label)
			return nil
		}
		time.Sleep(1500 * time.Millisecond)
	}
	if !seenUpdating {
		return fmt.Errorf("%s: ansible не стартовал (нода не ушла в updating)", label)
	}
	for i := 0; i < 150; i++ {
		data, err := apiQuery(c, c.O.Token, "query($id: String!) { getNode(id: $id) { lifeStatus } }",
			map[string]any{"id": nodeID})
		if err == nil {
			var parsed struct {
				GetNode struct {
					LifeStatus string `json:"lifeStatus"`
				} `json:"getNode"`
			}
			if json.Unmarshal(data, &parsed) == nil && parsed.GetNode.LifeStatus == "running" {
				fmt.Fprintf(w, "%s: нода running\n", label)
				return nil
			}
		}
		time.Sleep(3 * time.Second)
	}
	return fmt.Errorf("%s: нода не вернулась в running за отведённое время", label)
}

// ensureDefaultZone — get-or-create зона по умолчанию.
func ensureDefaultZone(c *Ctx, w io.Writer) (string, error) {
	data, err := gql(c, w, "{ getAllZone { id name isDefault } }", nil)
	if err != nil {
		return "", err
	}
	var parsed struct {
		GetAllZone []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			IsDefault bool   `json:"isDefault"`
		} `json:"getAllZone"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	for _, z := range parsed.GetAllZone {
		if z.IsDefault {
			return z.ID, nil
		}
	}
	if len(parsed.GetAllZone) > 0 {
		return parsed.GetAllZone[0].ID, nil
	}
	res, err := gql(c, w, "mutation($values: ZoneInput!) { createZone(values: $values) { id } }",
		map[string]any{"values": map[string]any{
			"name": "Default", "description": "Default zone",
			"supportsLocalNetwork":  c.O.ZoneLocalNetwork,
			"supportsGlobalNetwork": c.O.ZoneGlobalNetwork,
			"supportsVpn":           c.O.ZoneVpn,
			"isDefault":             true,
		}})
	if err != nil {
		return "", fmt.Errorf("createZone: %w", err)
	}
	var created struct {
		CreateZone struct {
			ID string `json:"id"`
		} `json:"createZone"`
	}
	if err := json.Unmarshal(res, &created); err != nil {
		return "", err
	}
	fmt.Fprintln(w, "зона Default создана")
	return created.CreateZone.ID, nil
}

func sanitizeNodeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if ok {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "core"
	}
	return out
}

// nodeLocalAddress — LAN-адрес self-ноды (dbms.host и localAddress ноды).
func nodeLocalAddress(c *Ctx) string {
	if v := strings.TrimSpace(c.O.LANIP); v != "" {
		return v
	}
	return "localhost"
}

// ensureNode — get-or-create core-нода с именем из --node-name/hostname
// (а не жёстко localhost), обновляет localAddress и пароль root.
func ensureNode(c *Ctx, w io.Writer, zoneID string) (string, error) {
	target := strings.TrimSpace(c.O.NodeName)
	if target == "" {
		target = sanitizeNodeName(c.O.Hostname)
	}
	data, err := gql(c, w, "{ getAllNode { id name host user isCore localAddress zone { id } } }", nil)
	if err != nil {
		return "", err
	}
	var parsed struct {
		GetAllNode []struct {
			ID, Name, Host, User string
			IsCore               bool   `json:"isCore"`
			LocalAddress         string `json:"localAddress"`
			Zone                 *struct {
				ID string `json:"id"`
			} `json:"zone"`
		} `json:"getAllNode"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", err
	}
	var found *struct {
		ID, Name, Host, User string
		IsCore               bool   `json:"isCore"`
		LocalAddress         string `json:"localAddress"`
		Zone                 *struct {
			ID string `json:"id"`
		} `json:"zone"`
	}
	for i := range parsed.GetAllNode {
		if parsed.GetAllNode[i].Name == target {
			found = &parsed.GetAllNode[i]
			break
		}
	}
	// Обратная совместимость: существующая core-нода с прежним именем
	// (например localhost) переименовывается в целевое.
	if found == nil {
		for i := range parsed.GetAllNode {
			if parsed.GetAllNode[i].IsCore {
				found = &parsed.GetAllNode[i]
				break
			}
		}
	}
	localAddr := nodeLocalAddress(c)
	if found != nil {
		values := map[string]any{}
		if found.Name != target {
			values["name"] = target
		}
		if found.Host == "" {
			values["host"] = "localhost"
		}
		if found.User != "root" {
			values["user"] = "root"
		}
		values["password"] = c.O.NodeRootPassword
		if localAddr != "" && found.LocalAddress != localAddr {
			values["localAddress"] = localAddr
		}
		if zoneID != "" && (found.Zone == nil || found.Zone.ID == "") {
			values["zone"] = zoneID
		}
		if !found.IsCore {
			values["isCore"] = true
		}
		if c.O.NetworkLocalCidr != "" {
			if strings.TrimSpace(c.O.NetworkLocalInterface) != "" && c.O.NetworkLocalInterface != "auto" {
				values["networkLocalInterface"] = c.O.NetworkLocalInterface
			}
			values["networkLocalCidr"] = c.O.NetworkLocalCidr
			values["manageLocalNetwork"] = c.O.ManageLocalNetwork
		}
		if len(values) > 0 {
			_, err := gql(c, w, "mutation($id: String!, $values: NodeUpdateInput!) { editNode(id: $id, values: $values) }",
				map[string]any{"id": found.ID, "values": values})
			if err != nil {
				return "", fmt.Errorf("editNode: %w", err)
			}
			fmt.Fprintf(w, "нода %s обновлена (localAddress=%s)\n", target, localAddr)
		}
		return found.ID, nil
	}
	values := map[string]any{
		"name": target, "host": "localhost", "user": "root",
		"password": c.O.NodeRootPassword, "autoCreateInstances": true,
		"isCore": true, "localAddress": localAddr,
	}
	if zoneID != "" {
		values["zone"] = zoneID
	}
	if c.O.NetworkLocalCidr != "" {
		if strings.TrimSpace(c.O.NetworkLocalInterface) != "" && c.O.NetworkLocalInterface != "auto" {
			values["networkLocalInterface"] = c.O.NetworkLocalInterface
		}
		values["networkLocalCidr"] = c.O.NetworkLocalCidr
		values["manageLocalNetwork"] = c.O.ManageLocalNetwork
	}
	res, err := gql(c, w, "mutation($values: NodeInput!) { createNode(values: $values) { id } }",
		map[string]any{"values": values})
	if err != nil {
		return "", fmt.Errorf("createNode: %w", err)
	}
	var created struct {
		CreateNode struct {
			ID string `json:"id"`
		} `json:"createNode"`
	}
	if err := json.Unmarshal(res, &created); err != nil {
		return "", err
	}
	fmt.Fprintf(w, "нода %s создана (root@localhost:22, localAddress=%s)\n", target, localAddr)
	return created.CreateNode.ID, nil
}

func setNodeDomainName(c *Ctx, w io.Writer, nodeID, scope, domain string) error {
	_, err := gql(c, w, fmt.Sprintf(
		"mutation($id: String!, $name: String) { setNodeDomain(id: $id, scope: %s, name: $name) { id } }", scope),
		map[string]any{"id": nodeID, "name": domain})
	if err != nil {
		return fmt.Errorf("setNodeDomain(%s): %w", domain, err)
	}
	fmt.Fprintf(w, "домен ноды: %s (%s)\n", domain, scope)
	return nil
}

// setNodeDomain — назначает домен ноды после ensureClusterDomains.
func setNodeDomain(c *Ctx, w io.Writer, nodeID string) error {
	domain := strings.ToLower(strings.TrimSpace(c.O.NodeDomain))
	if domain == "" {
		return nil
	}
	scope := "global"
	if isLocalBaseDomain(c.O.BaseDomain) || strings.HasSuffix(domain, ".megapolos.local") {
		scope = "local"
	}
	return setNodeDomainName(c, w, nodeID, scope, domain)
}

// syncRenamedNodeDomains — если core-нода была переименована (например из
// старого localhost), а её домены остались localhost.<root>, обновляем их на
// <node>.<root>, чтобы домены соответствовали имени ноды.
func syncRenamedNodeDomains(c *Ctx, w io.Writer, nodeID string) error {
	data, err := gql(c, w, "query($id: String!) { getNode(id: $id) { name localDomain { name } publicDomain { name } } }",
		map[string]any{"id": nodeID})
	if err != nil {
		return nil // best-effort: основную проверку делает doctor
	}
	var parsed struct {
		GetNode struct {
			Name         string                 `json:"name"`
			LocalDomain  *struct{ Name string } `json:"localDomain"`
			PublicDomain *struct{ Name string } `json:"publicDomain"`
		} `json:"getNode"`
	}
	if json.Unmarshal(data, &parsed) != nil {
		return nil
	}
	name := strings.ToLower(strings.TrimSpace(parsed.GetNode.Name))
	if name == "" || name == "localhost" {
		return nil
	}
	localName := ""
	if parsed.GetNode.LocalDomain != nil {
		localName = parsed.GetNode.LocalDomain.Name
	}
	if strings.HasPrefix(localName, "localhost.") {
		target := name + ".megapolos.local"
		if err := setNodeDomainName(c, w, nodeID, "local", target); err != nil {
			return err
		}
	}
	if !isLocalBaseDomain(c.O.BaseDomain) && strings.TrimSpace(c.O.BaseDomain) != "" {
		pubName := ""
		if parsed.GetNode.PublicDomain != nil {
			pubName = parsed.GetNode.PublicDomain.Name
		}
		if strings.HasPrefix(pubName, "localhost.") {
			target := name + "." + strings.ToLower(strings.TrimSpace(c.O.BaseDomain))
			if err := setNodeDomainName(c, w, nodeID, "global", target); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureRegistry — дефолтный docker registry (local/global host, megapolos/megapolos).
func ensureRegistry(c *Ctx, w io.Writer, nodeID string) error {
	data, err := gql(c, w, "{ getAllDockerRegistry { id name isDefault user password } }", nil)
	if err != nil {
		return err
	}
	var parsed struct {
		GetAllDockerRegistry []struct {
			Name      string `json:"name"`
			IsDefault bool   `json:"isDefault"`
			Password  string `json:"password"`
		} `json:"getAllDockerRegistry"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	for _, r := range parsed.GetAllDockerRegistry {
		if r.IsDefault {
			// Не перезаписываем пароль существующего registry: конфиг ядра
			// должен совпадать с БД и фактическим htpasswd.
			if r.Password != "" && r.Password != c.O.RegistryPassword {
				c.O.RegistryPassword = r.Password
				fmt.Fprintln(w, "registry уже существует — использую его текущий пароль")
			}
			return nil
		}
	}
	base := c.O.BaseDomain
	if base == "" {
		base = "megapolos.local"
	}
	// Домены registry (local/global) назначает ensureClusterDomains как
	// сущности Domain (docker_registry.local_domain_id/global_domain_id).
	// Строковые host-поля здесь не задаём: иначе в БД появятся имена, не
	// связанные с иерархией доменов.
	if c.O.RegistryPassword == "" {
		return fmt.Errorf("registry: пустой пароль (должен генерироваться установщиком)")
	}
	_, err = gql(c, w, "mutation($values: DockerRegistryInput!) { createDockerRegistry(values: $values) { id } }",
		map[string]any{"values": map[string]any{
			"name": "default", "port": 443, "node": nodeID,
			"user": "megapolos", "password": c.O.RegistryPassword, "isDefault": true,
		}})
	if err != nil {
		return fmt.Errorf("createDockerRegistry: %w", err)
	}
	fmt.Fprintf(w, "docker registry 'default' создан (домены назначит ensureClusterDomains, база %s)\n", base)
	return nil
}

// ensureClusterDomains — создаёт корневые/системные домены и домены нод по зонам.
func ensureClusterDomains(c *Ctx, w io.Writer) error {
	res, err := gql(c, w,
		"mutation($b: String, $l: String) { ensureClusterDomains(baseDomain: $b, localBaseDomain: $l) }",
		map[string]any{"b": c.O.BaseDomain, "l": "megapolos.local"})
	if err != nil {
		return fmt.Errorf("ensureClusterDomains: %w", err)
	}
	fmt.Fprintf(w, "домены кластера/нод подготовлены: %s\n", string(res))
	return nil
}

// stageKey → каноничный ключ стадии (для маркера, --retry-stage, --info).
const (
	stageInit            = "init"
	stagePrepareForCore  = "prepare-for-core"
	stageInstallRegistry = "install-registry"
)

func stageMarkerPath(key string) string {
	return "/var/lib/megapolos/stage-" + key + ".done"
}

func writeStageMarker(c *Ctx, key string) {
	if err := os.MkdirAll("/var/lib/megapolos", 0o755); err != nil {
		return
	}
	_ = os.WriteFile(stageMarkerPath(key), []byte("done"), 0o644)
}

// stageSpec — декларативное описание стадии ноды (label, мутация, артефакт).
type stageSpec struct {
	Key      string
	Label    string
	Mutation string
	// hasArtifact: возвращает true если стадия уже выполнена (артефакт на месте)
	HasArtifact func(c *Ctx) bool
	// onFailureHint: подсказка пользователю при провале стадии (ansible log)
	OnFailureHint string
}

// systemContainerArtifact — контейнер запущен и несёт метки системного
// приложения Megapolos (megapolos.system=true, system.key, megapolos_id).
func systemContainerArtifact(c *Ctx, name, key string) bool {
	if !outOK(c, "docker ps --format '{{.Names}}' | grep -qx "+name) {
		return false
	}
	lbl := func(label string) string {
		s, err := out(c, fmt.Sprintf("docker inspect -f '{{index .Config.Labels %q}}' %s 2>/dev/null || true", label, name))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(s)
	}
	return lbl("megapolos.system") == "true" &&
		lbl("megapolos.system.key") == key &&
		lbl("megapolos_id") != ""
}

func nodeStages() []stageSpec {
	return []stageSpec{
		{
			Key:      stageInit,
			Label:    "INIT (nginx, единый CA)",
			Mutation: "initNode",
			HasArtifact: func(c *Ctx) bool {
				return systemContainerArtifact(c, "nginx", "ingress")
			},
			OnFailureHint: "docker exec nginx nginx -t; docker logs --tail 50 nginx; journalctl -u megapolos-core -n 200 --no-pager",
		},
		{
			Key:      stagePrepareForCore,
			Label:    "PREPARE FOR CORE",
			Mutation: "prepareNodeForCore",
			HasArtifact: func(c *Ctx) bool {
				return sys.FileExists(c, c.Ex, "/data/nginx/conf/core.conf") &&
					systemContainerArtifact(c, "nginx", "ingress")
			},
			OnFailureHint: "docker exec nginx nginx -t; ls -la /data/nginx/conf/",
		},
		{
			Key:      stageInstallRegistry,
			Label:    "INSTALL REGISTRY",
			Mutation: "installRegistryToNode",
			HasArtifact: func(c *Ctx) bool {
				return systemContainerArtifact(c, "docker-registry", "registry")
			},
			OnFailureHint: "docker logs --tail 50 docker-registry; ls -la /data/registry/; journalctl -u megapolos-core -n 200 --no-pager",
		},
	}
}

// nodeChain — INIT → PREPARE FOR CORE → INSTALL REGISTRY (строго последовательно:
// стадии меняют state machine ноды). При --resume уже завершённые стадии
// (по маркеру И артефакту) пропускаются; при --retry-stage — запускается
// только указанная стадия (если её ещё нет). Перед каждой стадией — предикт
// артефакта: если его нет и маркер есть — пишем предупреждение (артефакт
// могли удалить руками) и перезапускаем.
func nodeChain(c *Ctx, w io.Writer, nodeID string) error {
	stages := nodeStages()
	// --retry-stage: фильтруем до одной стадии
	if c.O.RetryStage != "" {
		var filtered []stageSpec
		for _, s := range stages {
			if s.Key == c.O.RetryStage {
				filtered = append(filtered, s)
			}
		}
		if len(filtered) == 0 {
			return fmt.Errorf("--retry-stage=%s: неизвестная стадия (допустимо: %s, %s, %s)",
				c.O.RetryStage, stageInit, stagePrepareForCore, stageInstallRegistry)
		}
		stages = filtered
	}

	for _, stage := range stages {
		markerExists := sys.FileExists(c, c.Ex, stageMarkerPath(stage.Key))
		artifactOK := stage.HasArtifact(c)
		// --retry-stage: явный запрос повторить стадию — не пропускаем даже
		// при готовом артефакте/маркере.
		if c.O.RetryStage == "" && artifactOK {
			reason := " (по артефакту)"
			if markerExists {
				reason = " (по маркеру)"
			} else if c.O.Resume {
				reason = " (--resume)"
			}
			fmt.Fprintf(w, "%s: артефакт на месте — пропускаю%s\n", stage.Label, reason)
			writeStageMarker(c, stage.Key)
			continue
		}
		if markerExists && !artifactOK {
			fmt.Fprintf(w, "WARN: %s: маркер есть, но артефакта нет — перезапускаю\n", stage.Label)
			_ = os.Remove(stageMarkerPath(stage.Key))
		}
		fmt.Fprintf(w, "%s...\n", stage.Label)
		hadArtifact := stage.HasArtifact(c)
		if _, err := gql(c, w, fmt.Sprintf("mutation($id: String!) { %s(id: $id) }", stage.Mutation),
			map[string]any{"id": nodeID}); err != nil {
			return fmt.Errorf("%s: %w\nПодсказка: %s", stage.Label, err, stage.OnFailureHint)
		}
		done := func() bool { return !hadArtifact && stage.HasArtifact(c) }
		if err := waitNodeRunning(c, w, nodeID, stage.Label, done); err != nil {
			return err
		}
		// post-check: артефакт должен появиться (ansible смог перезаписать)
		if !stage.HasArtifact(c) {
			return fmt.Errorf("%s: ansible завершился (нода running), но артефакт не создан\n"+
				"Это значит ansible вернул exit 0, но задача не выполнилась — смотри:\n  %s\n"+
				"Либо покажи последний лог: installer --info",
				stage.Label, stage.OnFailureHint)
		}
		writeStageMarker(c, stage.Key)
	}
	return nil
}

// dbmsChain — DBMS из connectionString + приложение DatabaseSystem.
// host — localAddress ноды (не localhost), чтобы другие ноды могли
// подключаться к СУБД по LAN.
func dbmsChain(c *Ctx, w io.Writer, host string) error {
	if strings.TrimSpace(host) == "" {
		host = nodeLocalAddress(c)
	}
	dbmsData, err := gql(c, w, "{ getDbmss { id name host } }", nil)
	if err != nil {
		return err
	}
	var dbmsList struct {
		GetDbmss []struct {
			ID, Name, Host string
		} `json:"getDbmss"`
	}
	if err := json.Unmarshal(dbmsData, &dbmsList); err != nil {
		return err
	}
	dbmsName := c.O.DBName // install.ts: имя = БД из connectionString
	var existing *struct {
		ID, Name, Host string
	}
	for i := range dbmsList.GetDbmss {
		if dbmsList.GetDbmss[i].Name == dbmsName {
			existing = &dbmsList.GetDbmss[i]
		}
	}
	if existing == nil {
		if _, err := gql(c, w, "mutation($values: DbmsInput!) { createDbms(values: $values) { id } }",
			map[string]any{"values": map[string]any{
				"name": dbmsName, "type": "postgres", "host": host,
				"user": c.O.DBUser, "password": c.O.DBPass,
			}}); err != nil {
			return fmt.Errorf("createDbms: %w", err)
		}
		fmt.Fprintf(w, "DBMS %s создан (postgres@%s)\n", dbmsName, host)
	} else if existing.Host != host {
		if _, err := gql(c, w, "mutation($id: String!, $input: DbmsUpdateInput!) { editDbms(id: $id, input: $input) }",
			map[string]any{"id": existing.ID, "input": map[string]any{"host": host}}); err != nil {
			return fmt.Errorf("editDbms(host): %w", err)
		}
		fmt.Fprintf(w, "DBMS %s: host %q → %q\n", dbmsName, existing.Host, host)
	} else {
		fmt.Fprintf(w, "DBMS %s уже существует (host=%s)\n", dbmsName, host)
	}

	apps, err := gql(c, w, "{ getAllApp { id name } }", nil)
	if err != nil {
		return err
	}
	var appList struct {
		GetAllApp []struct {
			Name string `json:"name"`
		} `json:"getAllApp"`
	}
	if err := json.Unmarshal(apps, &appList); err != nil {
		return err
	}
	for _, a := range appList.GetAllApp {
		if a.Name == dbmsName {
			return nil // приложение DBMS уже есть
		}
	}
	if _, err := gql(c, w, "mutation($input: AppInput!) { installApp(input: $input) }",
		map[string]any{"input": map[string]any{
			"name": dbmsName, "description": dbmsName,
			"infrastructureType": "DatabaseSystem",
		}}); err != nil {
		return fmt.Errorf("installApp(dbms): %w", err)
	}
	fmt.Fprintf(w, "приложение %s предустановлено (database_system)\n", dbmsName)
	return nil
}

// deployGUIApp — GUI как приложение платформы (app-режим):
// repo → installApp → image → build → configuration → version → instance → swarm update.
// clusterSystemDomains — системные api/gui домены из ClusterSettings
// (global → local). Единый источник для GUI-приложения.
func clusterSystemDomains(c *Ctx, w io.Writer) (apiURL, guiDomain string) {
	data, err := gql(c, w, "{ getClusterSettings { localApiDomain { name } globalApiDomain { name } localGuiDomain { name } globalGuiDomain { name } } }", nil)
	if err != nil {
		return "", ""
	}
	var parsed struct {
		GetClusterSettings *struct {
			LocalApiDomain  *struct{ Name string } `json:"localApiDomain"`
			GlobalApiDomain *struct{ Name string } `json:"globalApiDomain"`
			LocalGuiDomain  *struct{ Name string } `json:"localGuiDomain"`
			GlobalGuiDomain *struct{ Name string } `json:"globalGuiDomain"`
		} `json:"getClusterSettings"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil || parsed.GetClusterSettings == nil {
		return "", ""
	}
	cs := parsed.GetClusterSettings
	if cs.GlobalApiDomain != nil && cs.GlobalApiDomain.Name != "" {
		apiURL = "https://" + cs.GlobalApiDomain.Name
	} else if cs.LocalApiDomain != nil && cs.LocalApiDomain.Name != "" {
		apiURL = "https://" + cs.LocalApiDomain.Name
	}
	if cs.GlobalGuiDomain != nil && cs.GlobalGuiDomain.Name != "" {
		guiDomain = cs.GlobalGuiDomain.Name
	} else if cs.LocalGuiDomain != nil && cs.LocalGuiDomain.Name != "" {
		guiDomain = cs.LocalGuiDomain.Name
	}
	return apiURL, guiDomain
}

func deployGUIApp(c *Ctx, w io.Writer, nodeID string) error {
	const appName = "megapolos-gui"

	apps, err := gql(c, w, "{ getAllApp { id name } }", nil)
	if err != nil {
		return err
	}
	var appList struct {
		GetAllApp []struct {
			ID, Name string
		} `json:"getAllApp"`
	}
	if err := json.Unmarshal(apps, &appList); err != nil {
		return err
	}
	appID := ""
	for _, a := range appList.GetAllApp {
		if a.Name == appName {
			appID = a.ID
		}
	}

	// repo get-or-create
	repos, err := gql(c, w, "{ getAllRepository { id name } }", nil)
	if err != nil {
		return err
	}
	var repoList struct {
		GetAllRepository []struct {
			ID, Name string
		} `json:"getAllRepository"`
	}
	if err := json.Unmarshal(repos, &repoList); err != nil {
		return err
	}
	repoID := ""
	for _, r := range repoList.GetAllRepository {
		if r.Name == appName {
			repoID = r.ID
		}
	}
	if repoID == "" {
		res, err := gql(c, w, "mutation($values: RepositoryInput!) { createRepository(values: $values) { id } }",
			map[string]any{"values": map[string]any{
				"name": appName, "url": srcURL(c, "megapolos-gui"), "repositoryType": "remote",
			}})
		if err != nil {
			return fmt.Errorf("createRepository: %w", err)
		}
		var created struct {
			CreateRepository struct {
				ID string `json:"id"`
			} `json:"createRepository"`
		}
		if err := json.Unmarshal(res, &created); err != nil {
			return err
		}
		repoID = created.CreateRepository.ID
	}

	if appID == "" {
		if _, err := gql(c, w, "mutation($input: AppInput!) { installApp(input: $input) }",
			map[string]any{"input": map[string]any{
				"name": appName, "description": appName,
				"infrastructureType": "Application",
			}}); err != nil {
			return fmt.Errorf("installApp(gui): %w", err)
		}
		apps2, err := gql(c, w, "{ getAllApp { id name } }", nil)
		if err != nil {
			return err
		}
		appList.GetAllApp = nil
		if err := json.Unmarshal(apps2, &appList); err != nil {
			return err
		}
		for _, a := range appList.GetAllApp {
			if a.Name == appName {
				appID = a.ID
			}
		}
		if appID == "" {
			return fmt.Errorf("приложение %s не найдено после installApp", appName)
		}
		fmt.Fprintln(w, "приложение megapolos-gui создано")
	} else {
		fmt.Fprintln(w, "приложение megapolos-gui уже есть — проверяю образ/версию/инстанс")
	}

	// edition: get-or-create издание GUI на ветке --gui-ref. Без него версия и
	// инстанс GUI оставались без edition (app.editions пуст, связи null).
	editionBranch := strings.TrimSpace(c.O.GUIRef)
	if editionBranch == "" {
		editionBranch = "main"
	}
	editionID := ""
	edData, err := gql(c, w, "{ getAllEdition { id branchName app { id } } }", nil)
	if err != nil {
		return err
	}
	var edList struct {
		GetAllEdition []struct {
			ID, BranchName string
			App            struct{ ID string `json:"id"` } `json:"app"`
		} `json:"getAllEdition"`
	}
	if err := json.Unmarshal(edData, &edList); err != nil {
		return err
	}
	for _, e := range edList.GetAllEdition {
		if e.App.ID == appID && e.BranchName == editionBranch {
			editionID = e.ID
			break
		}
	}
	if editionID == "" {
		edRes, err := gql(c, w, "mutation($values: EditionInput!) { createEdition(values: $values) { id } }",
			map[string]any{"values": map[string]any{
				"app": appID, "branchName": editionBranch, "title": editionBranch,
				"autoCreateVersions": false, "autoRunLint": false, "autoRunTests": false,
			}})
		if err != nil {
			return fmt.Errorf("createEdition(gui): %w", err)
		}
		var edParsed struct {
			CreateEdition struct {
				ID string `json:"id"`
			} `json:"createEdition"`
		}
		if err := json.Unmarshal(edRes, &edParsed); err != nil {
			return err
		}
		editionID = edParsed.CreateEdition.ID
		fmt.Fprintf(w, "издание GUI создано (id=%s, branch=%s)\n", editionID, editionBranch)
	} else {
		fmt.Fprintf(w, "издание GUI уже есть (id=%s, branch=%s)\n", editionID, editionBranch)
	}

	// image: get-or-create + сборка только если ещё не Built
	imageID := ""
	imageStatus := ""
	imgListData, err := gql(c, w, "{ getAllImage { id name status app { id } } }", nil)
	if err != nil {
		return err
	}
	var imgList struct {
		GetAllImage []struct {
			ID, Name, Status string
			App              struct {
				ID string `json:"id"`
			} `json:"app"`
		} `json:"getAllImage"`
	}
	if err := json.Unmarshal(imgListData, &imgList); err != nil {
		return err
	}
	for _, im := range imgList.GetAllImage {
		if im.Name == appName && im.App.ID == appID {
			imageID = im.ID
			imageStatus = im.Status
		}
	}
	if imageID == "" {
		res, err := gql(c, w, "mutation($values: ImageInput!) { createImage(values: $values) { id } }",
			map[string]any{"values": map[string]any{
				"app": appID, "name": appName, "image": appName,
				"innerPort": 80, "buildNumber": 1, "repository": repoID, "branch": c.O.GUIRef,
			}})
		if err != nil {
			return fmt.Errorf("createImage: %w", err)
		}
		var img struct {
			CreateImage struct {
				ID string `json:"id"`
			} `json:"createImage"`
		}
		if err := json.Unmarshal(res, &img); err != nil {
			return err
		}
		imageID = img.CreateImage.ID
	} else if imageStatus == "Built" {
		fmt.Fprintf(w, "образ GUI уже собран (image=%s)\n", imageID)
	}

	if imageStatus != "Built" {
		fmt.Fprintln(w, "сборка образа GUI (docker build + push в registry)…")
		if _, err := gql(c, w, "mutation($imageId: String!) { buildImage(imageId: $imageId) }",
			map[string]any{"imageId": imageID}); err != nil {
			return fmt.Errorf("buildImage: %w", err)
		}
		lastStatus := ""
		built := false
		for i := 0; i < 360; i++ { // до 30 минут: на слабых машинах npm-сборка идёт долго
			data, err := apiQuery(c, c.O.Token, "query($id: String!) { getImage(id: $id) { status } }",
				map[string]any{"id": imageID})
			if err == nil {
				var st struct {
					GetImage struct {
						Status string `json:"status"`
					} `json:"getImage"`
				}
				if json.Unmarshal(data, &st) == nil {
					s := st.GetImage.Status
					if s != lastStatus {
						lastStatus = s
						fmt.Fprintf(w, "  статус сборки: %s\n", s)
					}
					if s == "Built" {
						built = true
						break
					}
					if s == "Error" {
						return fmt.Errorf("сборка образа GUI завершилась ошибкой (status=Error); логи: journalctl -u megapolos-core")
					}
				}
			}
			time.Sleep(5 * time.Second)
		}
		if !built {
			return fmt.Errorf("образ GUI не собрался за 30 минут (последний статус: %s)", lastStatus)
		}
	}

	// configuration + app version: get-or-create
	verData, err := gql(c, w, "{ getAllAppVersion { id version versionComment buildNumber app { id } configuration { id } edition { id } images { id } } }", nil)
	if err != nil {
		return err
	}
	type guiVersion struct {
		ID, Version     string
		VersionComment  string `json:"versionComment"`
		BuildNumber     int
		App             struct{ ID string `json:"id"` } `json:"app"`
		Configuration   *struct {
			ID string `json:"id"`
		} `json:"configuration"`
		Edition *struct {
			ID string `json:"id"`
		} `json:"edition"`
		Images []struct {
			ID string `json:"id"`
		} `json:"images"`
	}
	var verList struct {
		GetAllAppVersion []guiVersion `json:"getAllAppVersion"`
	}
	if err := json.Unmarshal(verData, &verList); err != nil {
		return err
	}
	verID, confID := "", ""
	var matchedVer *guiVersion
	for i := range verList.GetAllAppVersion {
		v := &verList.GetAllAppVersion[i]
		if v.App.ID == appID && v.BuildNumber == 1 {
			verID = v.ID
			matchedVer = v
			if v.Configuration != nil {
				confID = v.Configuration.ID
			}
			break
		}
	}
	if verID == "" {
		// rootDomain: ядро (without_docker_swarm) требует его в createConfiguration,
		// а базовый домен создаётся отдельным шагом base-domain позже bootstrap —
		// поэтому здесь гарантируем его get-or-create.
		rootDomainID, err := ensureBaseDomain(c, w)
		if err != nil {
			return err
		}
		if confID == "" {
			confListData, err := gql(c, w, "{ getAllConfiguration { id name app { id } } }", nil)
			if err != nil {
				return err
			}
			var confList struct {
				GetAllConfiguration []struct {
					ID, Name string
					App      struct{ ID string `json:"id"` } `json:"app"`
				} `json:"getAllConfiguration"`
			}
			if err := json.Unmarshal(confListData, &confList); err != nil {
				return err
			}
			for _, cf := range confList.GetAllConfiguration {
				if cf.App.ID == appID && cf.Name == "default" {
					confID = cf.ID
					break
				}
			}
		}
		if confID == "" {
			confData := map[string]any{"name": "default", "services": []any{}}
			if rootDomainID != "" {
				confData["rootDomain"] = rootDomainID
			}
			conf, err := gql(c, w, "mutation($appId: String!, $configurationData: ConfigurationDataInput!) { createConfiguration(appId: $appId, configurationData: $configurationData) { id } }",
				map[string]any{"appId": appID, "configurationData": confData})
			if err != nil {
				return fmt.Errorf("createConfiguration: %w", err)
			}
			var confParsed struct {
				CreateConfiguration struct {
					ID string `json:"id"`
				} `json:"createConfiguration"`
			}
			if err := json.Unmarshal(conf, &confParsed); err != nil {
				return err
			}
			confID = confParsed.CreateConfiguration.ID
		}

		ver, err := gql(c, w, "mutation($d: AppVersionInput!, $images: [AppVersionImageInput!]!) { createAppVersion(appVersionData: $d, images: $images) { id } }",
			map[string]any{
				"d":      map[string]any{"app": appID, "configuration": confID, "buildNumber": 1, "version": "1.0.0", "edition": editionID},
				"images": []any{map[string]any{"imageId": imageID}},
			})
		if err != nil {
			return fmt.Errorf("createAppVersion: %w", err)
		}
		var verParsed struct {
			CreateAppVersion struct {
				ID string `json:"id"`
			} `json:"createAppVersion"`
		}
		if err := json.Unmarshal(ver, &verParsed); err != nil {
			return err
		}
		verID = verParsed.CreateAppVersion.ID
		fmt.Fprintf(w, "версия GUI создана (id=%s)\n", verID)
	} else {
		fmt.Fprintf(w, "версия GUI уже есть (id=%s, configuration=%s)\n", verID, confID)
	}

	// Если версия GUI уже существовала без издания — привязываем edition.
	if matchedVer != nil && (matchedVer.Edition == nil || matchedVer.Edition.ID != editionID) {
		images := []any{}
		for _, im := range matchedVer.Images {
			images = append(images, map[string]any{"imageId": im.ID})
		}
		if len(images) == 0 && imageID != "" {
			images = append(images, map[string]any{"imageId": imageID})
		}
		if _, err := gql(c, w, "mutation($id: String!, $d: AppVersionUpdateInput!, $images: [AppVersionImageInput!]!) { editAppVersion(id: $id, appVersionData: $d, images: $images) }",
			map[string]any{
				"id": verID,
				"d": map[string]any{
					"version": matchedVer.Version, "versionComment": matchedVer.VersionComment,
					"edition": editionID,
				},
				"images": images,
			}); err != nil {
			return fmt.Errorf("editAppVersion(edition): %w", err)
		}
		fmt.Fprintf(w, "издание версии GUI обновлено (id=%s, edition=%s)\n", verID, editionID)
	}

	// API URL и домен GUI — из ClusterSettings (единый источник после
	// ensureClusterDomains); fallback :5104 и outerPort:3000 убраны.
	clusterAPI, clusterGUI := clusterSystemDomains(c, w)
	apiURL := strings.TrimSpace(c.O.APIURL)
	if apiURL == "" {
		apiURL = clusterAPI
	}
	if apiURL == "" {
		return fmt.Errorf("не найден API-домен в cluster_settings (ensureClusterDomains не выполнен?); задайте --api-url")
	}
	guiDomain := strings.TrimSpace(c.O.GUIDomain)
	if guiDomain == "" {
		guiDomain = clusterGUI
	}
	if guiDomain == "" {
		return fmt.Errorf("не найден GUI-домен в cluster_settings; задайте --gui-domain")
	}
	c.O.GUIDomain = guiDomain
	if strings.TrimSpace(c.O.APIURL) == "" {
		c.O.APIURL = apiURL
	}

	// instance: get-or-create
	instData, err := gql(c, w, "{ getAllAppInstance { id name app { id } edition { id } } }", nil)
	if err != nil {
		return err
	}
	var instList struct {
		GetAllAppInstance []struct {
			ID, Name string
			App      struct{ ID string `json:"id"` } `json:"app"`
			Edition  *struct {
				ID string `json:"id"`
			} `json:"edition"`
		} `json:"getAllAppInstance"`
	}
	if err := json.Unmarshal(instData, &instList); err != nil {
		return err
	}
	instanceExists := false
	instanceID := ""
	instanceHasEdition := false
	for _, in := range instList.GetAllAppInstance {
		if in.Name == appName && in.App.ID == appID {
			instanceExists = true
			instanceID = in.ID
			instanceHasEdition = in.Edition != nil && in.Edition.ID != ""
			break
		}
	}
	if instanceExists && !instanceHasEdition {
		if _, err := gql(c, w, "mutation($id: String!, $values: AppInstanceUpdateInput!) { editAppInstance(id: $id, values: $values) }",
			map[string]any{"id": instanceID, "values": map[string]any{"edition": editionID}}); err != nil {
			return fmt.Errorf("editAppInstance(edition): %w", err)
		}
		fmt.Fprintf(w, "издание инстанса GUI обновлено (id=%s, edition=%s)\n", instanceID, editionID)
	}
	if !instanceExists {
		port := map[string]any{
			"role": "default", "innerPort": 80,
			"domain": map[string]any{
				"domainData": map[string]any{"name": guiDomain},
			},
		}
		container := map[string]any{
			"name": appName, "role": "app", "node": nodeID, "image": imageID,
			"ports": []any{port}, "volumes": []any{}, "dbs": []any{},
			"envs": []any{map[string]any{"name": "MEGAPOLOS_SERVER", "value": apiURL}},
		}
		// createConfiguratedInstance и updateNode — «тяжёлые»: внутри updateNode
		// ядро синхронно гоняет ansible (deploy_native + reconcile СУБД). Это
		// минуты работы, поэтому вызываем apiQueryLong (60 мин, без ретраев),
		// а не короткий apiQuery с повтором (иначе накладываются ansible-прогоны
		// и установка падает с "context deadline exceeded").
		if _, err := apiQueryLong(c, c.O.Token, "mutation($d: InstanceDataInput!, $v: ID!) { createConfiguratedInstance(instanceData: $d, appVersionId: $v) { id } }",
			map[string]any{
				"d": map[string]any{"name": appName, "edition": editionID, "containers": []any{container}},
				"v": verID,
			}); err != nil {
			return fmt.Errorf("createConfiguratedInstance: %w", err)
		}
		fmt.Fprintf(w, "приложение megapolos-gui подготовлено на https://%s (API %s); контейнер задеплоит финальный updateNode\n", guiDomain, apiURL)
	} else {
		fmt.Fprintf(w, "инстанс %s уже есть; контейнер обновит финальный updateNode\n", appName)
	}
	return nil
}

// verifySystemApps — проверяет через GraphQL systemApps/webServers и метки
// контейнеров, что registry/ingress созданы ядром и healthy.
func verifySystemApps(c *Ctx, w io.Writer, nodeID string) error {
	query := `{ systemApps { systemUniqueKey health lastError containers { dockerName } }
		webServers { id name healthStatus lastError node { id name } container { id dockerName } } }`
	var lastErr string
	for attempt := 0; attempt < 10; attempt++ {
		data, err := gql(c, w, query, nil)
		if err == nil {
			var parsed struct {
				SystemApps []struct {
					SystemUniqueKey string `json:"systemUniqueKey"`
					Health          string `json:"health"`
					LastError       string `json:"lastError"`
					Containers      []struct {
						DockerName string `json:"dockerName"`
					} `json:"containers"`
				} `json:"systemApps"`
				WebServers []struct {
					ID           string `json:"id"`
					Name         string `json:"name"`
					HealthStatus string `json:"healthStatus"`
					LastError    string `json:"lastError"`
					Node         *struct {
						ID string `json:"id"`
					} `json:"node"`
					Container *struct {
						ID         string `json:"id"`
						DockerName string `json:"dockerName"`
					} `json:"container"`
				} `json:"webServers"`
			}
			if uerr := json.Unmarshal(data, &parsed); uerr != nil {
				return fmt.Errorf("systemApps: разбор ответа: %w", uerr)
			}
			byKey := map[string]string{}
			lastErrByKey := map[string]string{}
			for _, a := range parsed.SystemApps {
				byKey[a.SystemUniqueKey] = a.Health
				lastErrByKey[a.SystemUniqueKey] = a.LastError
			}
			var problems []string
			if byKey["registry"] == "" {
				problems = append(problems, "systemApp registry отсутствует")
			} else if byKey["registry"] != "healthy" {
				problems = append(problems, fmt.Sprintf("registry health=%s %s", byKey["registry"], lastErrByKey["registry"]))
			}
			if byKey["ingress"] == "" {
				problems = append(problems, "systemApp ingress отсутствует")
			} else if byKey["ingress"] != "healthy" {
				problems = append(problems, fmt.Sprintf("ingress health=%s %s", byKey["ingress"], lastErrByKey["ingress"]))
			}
			wsFound := false
			for _, ws := range parsed.WebServers {
				if ws.Node != nil && ws.Node.ID == nodeID {
					wsFound = true
					if ws.Container == nil {
						problems = append(problems, "webServer не связан с container")
					}
					if ws.HealthStatus != "" && ws.HealthStatus != "healthy" {
						problems = append(problems, fmt.Sprintf("webServer health=%s %s", ws.HealthStatus, ws.LastError))
					}
				}
			}
			if !wsFound {
				problems = append(problems, "webServer для core-ноды отсутствует (web_server.node_id)")
			}
			if !systemContainerArtifact(c, "nginx", "ingress") {
				problems = append(problems, "контейнер nginx без системных меток megapolos.system.key=ingress/megapolos_id")
			}
			if !systemContainerArtifact(c, "docker-registry", "registry") {
				problems = append(problems, "контейнер docker-registry без системных меток megapolos.system.key=registry/megapolos_id")
			}
			if len(problems) == 0 {
				fmt.Fprintln(w, "системные приложения registry/ingress healthy, метки и связи на месте")
				return nil
			}
			lastErr = strings.Join(problems, "; ")
		} else {
			lastErr = err.Error()
		}
		select {
		case <-c.Done():
			return c.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return fmt.Errorf("проверка системных приложений не прошла: %s", lastErr)
}

// verifyRegistryConsistency — docker_registry.container указывает на системный
// контейнер, а user/password совпадают с config.json ядра.
func verifyRegistryConsistency(c *Ctx, w io.Writer) error {
	cfgPath := filepath.Join(c.O.InstallDir, "megapolos-core", "config", "config.json")
	var cfg struct {
		RegistryUser     string `json:"registryUser"`
		RegistryPassword string `json:"registryPassword"`
	}
	if b, err := os.ReadFile(cfgPath); err == nil {
		if json.Unmarshal(b, &cfg) != nil {
			return fmt.Errorf("config.json не разобран: %s", cfgPath)
		}
	}
	data, err := gql(c, w, "{ getAllDockerRegistry { id name isDefault user password container { id dockerName } } }", nil)
	if err != nil {
		return fmt.Errorf("getAllDockerRegistry: %w", err)
	}
	var parsed struct {
		GetAllDockerRegistry []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			IsDefault bool   `json:"isDefault"`
			User      string `json:"user"`
			Password  string `json:"password"`
			Container *struct {
				ID         string `json:"id"`
				DockerName string `json:"dockerName"`
			} `json:"container"`
		} `json:"getAllDockerRegistry"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	var reg *struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		IsDefault bool   `json:"isDefault"`
		User      string `json:"user"`
		Password  string `json:"password"`
		Container *struct {
			ID         string `json:"id"`
			DockerName string `json:"dockerName"`
		} `json:"container"`
	}
	for i := range parsed.GetAllDockerRegistry {
		if parsed.GetAllDockerRegistry[i].IsDefault {
			reg = &parsed.GetAllDockerRegistry[i]
			break
		}
	}
	if reg == nil {
		return fmt.Errorf("default DockerRegistry не найден")
	}
	if reg.Container == nil || reg.Container.ID == "" {
		return fmt.Errorf("DockerRegistry.container не привязан к системному контейнеру")
	}
	if reg.Container.DockerName != "" && reg.Container.DockerName != "docker-registry" {
		return fmt.Errorf("DockerRegistry.container=%s, ожидался docker-registry", reg.Container.DockerName)
	}
	if cfg.RegistryUser != "" && reg.User != cfg.RegistryUser {
		return fmt.Errorf("DockerRegistry.user=%q ≠ config.json registryUser=%q", reg.User, cfg.RegistryUser)
	}
	if cfg.RegistryPassword != "" && reg.Password != cfg.RegistryPassword {
		return fmt.Errorf("DockerRegistry.password ≠ config.json registryPassword")
	}
	fmt.Fprintln(w, "DockerRegistry согласован с config.json и системным контейнером")
	return nil
}

// bootstrapStep: платформенная оркестрация через GraphQL (порт install.ts).
// Идёт ПОСЛЕ token (нужен запущенный API). Маркер — чтобы не гонять ansible
// при повторных запусках без смены режима.
func bootstrapStep() Step {
	mode := func(o *Opts) string {
		switch {
		case !o.GUI:
			return "none"
		case o.GUIApp:
			return "app"
		default:
			return "static"
		}
	}
	marker := func(o *Opts) string { return filepath.Join(o.InstallDir, ".megapolos-bootstrap") }
	return StepFunc{
		N: "bootstrap",
		// ВАЖНО: без зависимости от "swarm" — в native-режиме шаг swarmStep не
		// добавляется в DAG, и ссылка на него оставила бы bootstrap без готовых
		// зависимостей (зависание runner'а).
		D: []string{"token", "core:compat", "ansible", "docker-images", "network:local"},
		DetectF: func(c *Ctx) (bool, string) {
			// --retry-stage: форсируем запуск даже при готовом маркере,
			// иначе запрошенная стадия никогда не перезапустится.
			if c.O.RetryStage != "" {
				return false, ""
			}
			nodeName := c.O.NodeName
			if nodeName == "" {
				nodeName = sanitizeNodeName(c.O.Hostname)
			}
			mark := mode(c.O) + "|graphql|" + nodeName
			b, err := os.ReadFile(marker(c.O))
			if err == nil && string(b) == mark {
				return true, "bootstrap уже выполнен (режим " + mode(c.O) + ")"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			// платформа ходит на ноду по ssh2 (порт 22 зашит): нужен root-вход по паролю
			if err := sh(c, w, fmt.Sprintf("echo 'root:%s' | chpasswd", c.O.NodeRootPassword)); err != nil {
				return err
			}
			if err := writeFile(c, w, "/etc/ssh/sshd_config.d/60-megapolos-root.conf", RenderSshdDropin(), 0o644, ""); err != nil {
				return err
			}
			if err := sh(c, w, "rm -f /etc/ssh/sshd_config.d/50-cloud-init.conf /etc/ssh/sshd_config.d/60-cloudimg-settings.conf"); err != nil {
				return err
			}
			if err := sh(c, w, "sshd -t && (systemctl reload ssh || systemctl reload sshd)"); err != nil {
				return err
			}

			if _, err := ensureBaseDomain(c, w); err != nil {
				return err
			}
			zoneID, err := ensureDefaultZone(c, w)
			if err != nil {
				return err
			}
			nodeID, err := ensureNode(c, w, zoneID)
			if err != nil {
				return err
			}
			if err := ensureRegistry(c, w, nodeID); err != nil {
				return err
			}
			if err := ensureClusterDomains(c, w); err != nil {
				return err
			}
			if err := setNodeDomain(c, w, nodeID); err != nil {
				return err
			}
			if err := syncRenamedNodeDomains(c, w, nodeID); err != nil {
				return err
			}

			// --retry-stage: выполняем ТОЛЬКО запрошенную стадию (nodeChain
			// отфильтрует по RetryStage) и выходим — не трогаем GUI, dbmsChain
			// и bootstrap-маркер, чтобы не переустанавливать всё целиком.
			if c.O.RetryStage != "" {
				return nodeChain(c, w, nodeID)
			}

			// DBMS создаём ДО initNode: иначе reconcile СУБД на init не видит
			// запись, а dbms.host остаётся localhost. host = localAddress ноды.
			if err := dbmsChain(c, w, nodeLocalAddress(c)); err != nil {
				return err
			}

			if err := nodeChain(c, w, nodeID); err != nil {
				return err
			}
			if err := verifySystemApps(c, w, nodeID); err != nil {
				return err
			}

			if c.O.GUIApp {
				if err := deployGUIApp(c, w, nodeID); err != nil {
					return err
				}
			}

			// Финальный updateNode выполняется ВСЕГДА (даже без GUI): ядро
			// синхронизирует ingress/registry и применяет reconcile СУБД
			// (listen_addresses/pg_hba/dbms.host).
			fmt.Fprintln(w, "финальный updateNode (init:false)…")
			if _, err := apiQueryLong(c, c.O.Token, "mutation($id: String!) { updateNode(id: $id, init: false, withRebuild: false, containerIds: []) }",
				map[string]any{"id": nodeID}); err != nil {
				return fmt.Errorf("финальный updateNode: %w", err)
			}
			if err := verifySystemApps(c, w, nodeID); err != nil {
				return err
			}
			if err := verifyRegistryConsistency(c, w); err != nil {
				return err
			}

			nodeName := c.O.NodeName
			if nodeName == "" {
				nodeName = sanitizeNodeName(c.O.Hostname)
			}
			if err := os.WriteFile(marker(c.O), []byte(mode(c.O)+"|graphql|"+nodeName), 0o644); err != nil {
				return err
			}
			apiForMotd := c.O.APIURL
			if apiForMotd == "" {
				apiForMotd, _ = clusterSystemDomains(c, w)
			}
			_ = os.WriteFile("/etc/motd", []byte(RenderMotd(c.O.Token, apiForMotd, guiURL(c.O))), 0o644)
			fmt.Fprintf(w, "bootstrap завершён (режим %s)\n", mode(c.O))
			return nil
		},
	}
}

// ansibleStep: плейбуки платформы требуют ansible-core >= 2.14
// (community.general.ansible_galaxy_install и др.); jammy тащит ansible 2.10
// из репо — слишком старый. Ставим ansible-core 2.16 в venv /opt/ansible-venv
// (оффлайн — wheels из bundle/pip), коллекции community.* — из
// bundle/ansible-collections или galaxy. Симлинки в /usr/local/bin перекрывают
// дистрибутивный /usr/bin/ansible* (PATH).
func ansibleStep() Step {
	venv := "/opt/ansible-venv"
	ansibleTooOld := func(c *Ctx) bool {
		// noble: "ansible [core 2.16.x]"; jammy: "ansible 2.10.8" (legacy)
		v, err := out(c, "PATH="+venv+"/bin:$PATH ansible --version 2>/dev/null | head -1")
		if err != nil || v == "" {
			return true
		}
		var major, minor int
		if strings.Contains(v, "core") {
			fmt.Sscanf(v[strings.Index(v, "core")+5:], "%d.%d", &major, &minor)
		} else {
			fmt.Sscanf(strings.TrimPrefix(v, "ansible "), "%d.%d", &major, &minor)
		}
		return major*100+minor < 214
	}
	return StepFunc{
		N: "ansible", D: []string{"packages"},
		DetectF: func(c *Ctx) (bool, string) {
			if ansibleTooOld(c) {
				return false, ""
			}
			if outOK(c, "ansible-doc community.general.ansible_galaxy_install >/dev/null 2>&1") {
				return true, "ansible-core >= 2.14, коллекции на месте"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if !ansibleTooOld(c) {
				fmt.Fprintln(w, "ansible достаточно свежий, только коллекции")
			} else {
				fmt.Fprintln(w, "дистрибутивный ansible слишком старый — ставлю ansible-core 2.16 в venv")
				shTolerant(c, w, "apt-get update") // lists могли протухнуть/быть пустыми
				if err := sh(c, w, aptCmd+" install python3-venv python3-pip"); err != nil {
					return err
				}
				pipArgs := "ansible-core==2.16.14"
				if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, filepath.Join(c.O.BundleDir, "pip")) {
					pipArgs = "--no-index --find-links " + filepath.Join(c.O.BundleDir, "pip") + " ansible-core==2.16.14"
				}
				if err := sh(c, w, fmt.Sprintf(
					"python3 -m venv %s && %s/bin/pip install %s", venv, venv, pipArgs)); err != nil {
					return err
				}
				if err := sh(c, w, fmt.Sprintf(
					"for b in ansible ansible-playbook ansible-galaxy ansible-doc; do ln -sf %s/bin/$b /usr/local/bin/$b; done", venv)); err != nil {
					return err
				}
				// плейбуки платформы делают pip install с --break-system-packages —
				// jammy pip 22.0.2 флаг не знает. Обновляем системный pip.
				pipUp := "pip3 install --upgrade pip setuptools wheel"
				if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, filepath.Join(c.O.BundleDir, "pip")) {
					pipUp = "pip3 install --no-index --find-links " + filepath.Join(c.O.BundleDir, "pip") + " --upgrade pip setuptools wheel"
				}
				if err := sh(c, w, pipUp); err != nil {
					return err
				}
				if err := sh(c, w, "pip3 --version && python3 -m pip install --help | grep -q break-system-packages"); err != nil {
					return fmt.Errorf("системный pip не обновился (--break-system-packages недоступен): %w", err)
				}
			}
			// коллекции: из бандла (оффлайн) или galaxy (онлайн)
			bundleCol := filepath.Join(c.O.BundleDir, "ansible-collections")
			if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, bundleCol) {
				if err := sh(c, w, "/usr/local/bin/ansible-galaxy collection install "+bundleCol+"/*.tar.gz"); err != nil {
					return err
				}
			} else {
				if err := sh(c, w, "for i in 1 2 3; do ansible-galaxy collection install community.general:9.5.8 community.docker:4.3.1 community.crypto:2.22.3 && exit 0; sleep 5; done; exit 1"); err != nil {
					return err
				}
			}
			// venv ansible не видит dist-packages коллекции — но они нам и не нужны,
			// galaxy ставит в ~/.ansible/collections (root)
			return sh(c, w, "ansible-doc community.general.ansible_galaxy_install >/dev/null")
		},
	}
}
