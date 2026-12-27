package steps

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"megapolos/installer/internal/sys"
)

// ---- helpers ---------------------------------------------------------------

const aptCmd = "apt-get -y -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold"

var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive"}

func sh(c *Ctx, w io.Writer, cmd string) error {
	fmt.Fprintf(w, "$ %s\n", cmd)
	return c.Ex.Run(c, sys.RunOpts{Cmd: cmd, Env: aptEnv}, w)
}

// shTolerant — выполнить, при ошибке только предупредить (как `|| warn` в bash).
func shTolerant(c *Ctx, w io.Writer, cmd string) {
	if err := sh(c, w, cmd); err != nil {
		fmt.Fprintf(w, "WARN: %s: %v\n", cmd, err)
	}
}

func out(c *Ctx, cmd string) (string, error) {
	return c.Ex.Output(c, sys.RunOpts{Cmd: cmd})
}

func outOK(c *Ctx, cmd string) bool {
	_, err := out(c, cmd)
	return err == nil
}

// asSvc — команда от сервисного юзера (sudo -u megapolos -H bash -c).
func asSvc(c *Ctx, w io.Writer, cmd string) error {
	fmt.Fprintf(w, "$ [as %s] %s\n", c.O.SvcUser, cmd)
	return c.Ex.Run(c, sys.RunOpts{Cmd: cmd, User: c.O.SvcUser}, w)
}

func writeFile(c *Ctx, w io.Writer, path, content string, perm os.FileMode, owner string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		return err
	}
	fmt.Fprintf(w, "записан %s\n", path)
	if owner != "" {
		return sh(c, w, fmt.Sprintf("chown %s %s", owner, path))
	}
	return nil
}

// writeSecretFile — сохранить секрет в файл 0600 (идемпотентно).
func writeSecretFile(path, value string, enabled bool) {
	if !enabled || value == "" {
		return
	}
	_ = os.WriteFile(path, []byte(value+"\n"), 0o600)
	_ = os.Chmod(path, 0o600)
}

// npmOffline — флаг --offline для npm, если бандл с кэшем.
func npmOffline(c *Ctx) string {
	if c.O.BundleDir == "" {
		return ""
	}
	if sys.FileExists(c, c.Ex, filepath.Join(c.O.BundleDir, "npm-cache.tar.gz")) ||
		sys.FileExists(c, c.Ex, filepath.Join(c.O.BundleDir, "npm-cache-root.tar.gz")) {
		return "--offline"
	}
	return ""
}

// aptUpdate — apt-get update, толерантный к оффлайну: в бандл-режиме сети
// может не быть вообще (КИИ) → короткие таймауты, чтобы не висеть по 120с.
func aptUpdate(c *Ctx, w io.Writer) {
	cmd := "apt-get update"
	if c.O.BundleDir != "" {
		cmd = "apt-get -o Acquire::http::Timeout=5 -o Acquire::https::Timeout=5 -o Acquire::Retries=0 update"
	}
	shTolerant(c, w, cmd)
}

// needSwap — RAM < 8G → swap нужен (vite build ест до 3G heap).
func needSwap(c *Ctx) bool {
	out, err := c.Ex.Output(c, sys.RunOpts{Cmd: "awk '/MemTotal/ {print $2}' /proc/meminfo"})
	if err != nil {
		return true
	}
	kb, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return true
	}
	return kb < 8*1024*1024
}

// shaMarker — маркер «npm install/build сделан для этого коммита».
func shaMarkerPath(dir string) string { return filepath.Join(dir, ".megapolos-sha") }

func headSHA(c *Ctx, dir string) string {
	sha, err := c.Ex.Output(c, sys.RunOpts{Cmd: "git rev-parse HEAD", Dir: dir})
	if err != nil {
		return ""
	}
	return sha
}

func shaMarkerDetect(c *Ctx, dir, extra string) (bool, string) {
	if !sys.FileExists(c, c.Ex, filepath.Join(dir, "node_modules")) {
		return false, ""
	}
	marker, err := os.ReadFile(shaMarkerPath(dir))
	if err != nil {
		return false, ""
	}
	cur := headSHA(c, dir)
	if cur != "" && strings.TrimSpace(string(marker)) == cur {
		if extra == "" || sys.FileExists(c, c.Ex, extra) {
			return true, "node_modules актуальны для " + cur[:8]
		}
	}
	return false, ""
}

func writeSHAMarker(c *Ctx, dir string) {
	if sha := headSHA(c, dir); sha != "" {
		_ = os.WriteFile(shaMarkerPath(dir), []byte(sha+"\n"), 0o644)
	}
}

// tailBuf — кольцевой буфер последних ~8 КБ вывода (для детекта фаталок npm).
type tailBuf struct{ b []byte }

func (t *tailBuf) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 8192 {
		t.b = append([]byte(nil), t.b[len(t.b)-8192:]...)
	}
	return len(p), nil
}

// npmRetry — 3 попытки npm (сеть флакает); прерванный install оставляет
// недокачанные пакеты в node_modules → чистим перед повтором.
// На попытку — 20 мин: node-pre-gyp/node-gyp качают с nodejs.org мимо npm-таймаутов
// и могут виснуть на чёрных дырах в сети (наблюдали ESTABLISHED без трафика).
// ENOTCACHED — детерминированная ошибка кэша: повторять бессмысленно, выходим сразу.
func npmRetry(c *Ctx, w io.Writer, dir string, args string) error {
	var err error
	for i := 1; i <= 3; i++ {
		attemptCtx, cancel := context.WithTimeout(c, 20*time.Minute)
		attempt := &Ctx{Context: attemptCtx, Ex: c.Ex, O: c.O}
		var tail tailBuf
		err = asSvc(attempt, io.MultiWriter(w, &tail), fmt.Sprintf("cd %s && npm %s", dir, args))
		cancel()
		if err == nil {
			return nil
		}
		if bytes.Contains(tail.b, []byte("ENOTCACHED")) {
			return fmt.Errorf("npm %s: ENOTCACHED — оффлайн-кэш неполон или registry не совпадает с ключами кэша: %w", args, err)
		}
		fmt.Fprintf(w, "WARN: npm %s — попытка %d/3 неудачна (%v), повтор через 15с\n", args, i, err)
		_ = asSvc(c, w, "rm -rf "+dir+"/node_modules")
		select {
		case <-c.Done():
			return c.Err()
		case <-time.After(15 * time.Second):
		}
	}
	return fmt.Errorf("npm %s: 3 попытки исчерпаны: %w", args, err)
}

// cloneOrPull — клонировать/обновить репозиторий и переключиться на ref
// (ветка, тег или sha коммита).
func cloneOrPull(repo, ref string) func(*Ctx, io.Writer) error {
	return func(c *Ctx, w io.Writer) error {
		dir := filepath.Join(c.O.InstallDir, repo)
		if err := sh(c, w, fmt.Sprintf("mkdir -p %s && chown %s:%s %s", c.O.InstallDir, c.O.SvcUser, c.O.SvcUser, c.O.InstallDir)); err != nil {
			return err
		}
		url := srcURL(c, repo)
		// «dubious ownership» (git>=2.35.2, в т.ч. бэкпорт в jammy 2.34.1):
		// git отвергает репо, владелец которого ≠ текущий юзер. Исключение на
		// system-уровне (действует для root и svc, любые пути) — надёжнее,
		// чем per-user global config (зависит от HOME под sudo).
		shTolerant(c, w, "git config --system --replace-all safe.directory '*'")
		if sys.FileExists(c, c.Ex, filepath.Join(dir, ".git")) {
			// root-вмешательства прошлых прогонов оставляли root-owned файлы
			// внутри .git → чиним владельца всего репо перед git-операциями
			shTolerant(c, w, fmt.Sprintf("find %s/.git -user root -print -quit | grep -q . && chown -R %s:%s %s || true", dir, c.O.SvcUser, c.O.SvcUser, dir))
			if err := asSvc(c, w, fmt.Sprintf("cd %s && git fetch --all --tags --prune", dir)); err != nil {
				fmt.Fprintf(w, "WARN: git fetch: %v (оффлайн? продолжаю на локальной копии)\n", err)
			}
		} else {
			if err := sh(c, w, "rm -rf "+dir); err != nil {
				return err
			}
			fmt.Fprintf(w, "клонирую %s → %s\n", url, dir)
			if err := asSvc(c, w, fmt.Sprintf("git clone --progress %s %s", url, dir)); err != nil {
				return err
			}
		}
		// checkout ref; pull только для веток (для sha/тега ff-only упадёт — это норма)
		if err := asSvc(c, w, fmt.Sprintf("cd %s && git checkout %s && (git pull --ff-only origin %s || true)", dir, ref, ref)); err != nil {
			return fmt.Errorf("ref %q не найден в %s: %w", ref, repo, err)
		}
		return asSvc(c, w, fmt.Sprintf("cd %s && echo 'установлен ревизия:' $(git rev-parse HEAD) && git log -1 --oneline", dir))
	}
}

// ---- шаги ------------------------------------------------------------------

// All строит полный список шагов установки.
// guiURL — публичный URL GUI для отображения в motd/сводке.
func guiURL(o *Opts) string {
	if !o.GUI {
		return ""
	}
	if o.GUIApp {
		if o.GUIDomain == "" {
			return ""
		}
		return "https://" + o.GUIDomain + "/"
	}
	// static nginx: внешний порт неизвестен ядру; показываем LAN IP
	ip := o.LANIP
	if ip == "" {
		ip = "<ip>"
	}
	if o.GUITLS {
		return "https://" + ip + ":4443/"
	}
	return "http://" + ip + ":8080/"
}

func All(o *Opts) []Step {
	coreDir := filepath.Join(o.InstallDir, "megapolos-core")
	guiDir := filepath.Join(o.InstallDir, "megapolos-gui")

	steps := []Step{
		StepFunc{
			N: "wipe", D: nil,
			DetectF: func(c *Ctx) (bool, string) {
				if !c.O.Wipe {
					return true, "очистка отключена (--wipe)"
				}
				return false, ""
			},
			RunF: func(c *Ctx, w io.Writer) error {
				fmt.Fprintln(w, "=== Очистка предыдущей установки ===")

				// 1. Останавливаем и удаляем systemd-юниты
				for _, unit := range []string{"megapolos-core.service"} {
					shTolerant(c, w, "systemctl stop "+unit+" 2>/dev/null || true")
					shTolerant(c, w, "systemctl disable "+unit+" 2>/dev/null || true")
					shTolerant(c, w, "rm -f /etc/systemd/system/"+unit+" /lib/systemd/system/"+unit)
				}
				shTolerant(c, w, "systemctl daemon-reload")

				// 2. Убираем nginx-конфиги megapolos
				shTolerant(c, w, "rm -f /etc/nginx/sites-available/megapolos* /etc/nginx/sites-enabled/megapolos*")
				shTolerant(c, w, "nginx -t 2>/dev/null && systemctl reload nginx 2>/dev/null || true")

				// 3. Останавливаем и удаляем docker-контейнеры платформы:
				// именованные legacy megapolos-* и системные nginx/docker-registry
				// по меткам megapolos.system=true / megapolos_id.
				shTolerant(c, w, "docker ps -aq --filter name=megapolos | xargs -r docker rm -f 2>/dev/null || true")
				shTolerant(c, w, "docker ps -aq --filter label=megapolos.system=true | xargs -r docker rm -f 2>/dev/null || true")
				shTolerant(c, w, "docker ps -aq --filter label=megapolos_id | xargs -r docker rm -f 2>/dev/null || true")

				// 3a. Данные системных приложений:
				//   /data/nginx   — конфиги/сертификаты ingress, пересоздаются ядром;
				//   /data/registry — образы и htpasswd registry; сохраняем при
				//   обычном --wipe, удаляем только при полном сбросе (--reset-db).
				if c.O.InstallDir != "" && c.O.InstallDir != "/" {
					fmt.Fprintln(w, "удаляю /data/nginx (конфиги ingress пересоздаст ядро)")
					shTolerant(c, w, "rm -rf /data/nginx")
				}
				if c.O.ResetDB {
					fmt.Fprintln(w, "удаляю /data/registry (--reset-db: образы и htpasswd registry)")
					shTolerant(c, w, "rm -rf /data/registry")
				} else {
					fmt.Fprintln(w, "сохраняю /data/registry (для удаления образов используйте --wipe --reset-db)")
				}

				// 3b. Локальная сеть: удаляем netplan только если он наш.
				if b, err := os.ReadFile(localNetworkFile); err == nil {
					if isManagedLocalNetplan(string(b)) {
						fmt.Fprintf(w, "удаляю %s (Managed by Megapolos)\n", localNetworkFile)
						shTolerant(c, w, "rm -f "+localNetworkFile)
						shTolerant(c, w, "netplan generate && netplan apply")
					} else {
						fmt.Fprintf(w, "сохраняю %s (ручной файл, не управляется Megapolos)\n", localNetworkFile)
					}
				}

				// 4. Удаляем каталог установки
				if c.O.InstallDir != "" && c.O.InstallDir != "/" {
					fmt.Fprintf(w, "удаляю %s\n", c.O.InstallDir)
					shTolerant(c, w, "rm -rf "+c.O.InstallDir)
				}

				// 5. Сбрасываем маркеры стадий — вайп = прогнать стадии заново.
				shTolerant(c, w, "rm -f /var/lib/megapolos/stage-*.done")

				// При полном сбросе (--reset-db) убираем и память установщика
				// целиком: installer.cfg с доменами/секретами. Без --reset-db
				// cfg оставляем — секреты нужны на случай живой БД (иначе
				// новый пароль роли ≠ БД → 28P01). Домены при вайпе и так
				// сбрасываются в дефолт отдельно (см. main.go).
				if c.O.ResetDB {
					shTolerant(c, w, "rm -rf /var/lib/megapolos")
				}

				// 6. Чистим кэш токенов/секретов (пересоздадутся)
				shTolerant(c, w, "rm -f /root/megapolos-token.txt")

				// 7. Убеждаемся, что postgresql работает
				if out, err := exec.Command("systemctl", "enable", "--now", "postgresql").CombinedOutput(); err != nil {
					fmt.Fprintf(w, "WARN: postgresql не запущен: %s\n%s\n", err, string(out))
					fmt.Fprintf(w, "Установите вручную: apt install postgresql-%d\n", c.O.PgMajor)
				}

				// 8. Сброс БД (если включён)
				if c.O.ResetDB {
					fmt.Fprintln(w, "=== Сброс БД ===")
					dbName, dbUser := c.O.DBName, c.O.DBUser
					shTolerant(c, w, fmt.Sprintf("sudo -u postgres dropdb --if-exists %s", dbName))
					shTolerant(c, w, fmt.Sprintf("sudo -u postgres dropuser --if-exists %s", dbUser))
					fmt.Fprintf(w, "БД %s и роль %s удалены (пересоздадутся на шаге db)\n", dbName, dbUser)
				}

				fmt.Fprintln(w, "=== Очистка завершена ===")
				return nil
			},
		},
		StepFunc{
			N: "compat", D: nil,
			DetectF: func(c *Ctx) (bool, string) {
				if c.O.ForceCompat {
					return true, "проверка совместимости отключена (--force-compatibility)"
				}
				if c.O.RepoPackages {
					return true, "пакеты из репозиториев (--repo-packages) — дефолты совместимы"
				}
				if c.O.BundleDir == "" {
					return true, "бандл не используется"
				}
				distroFile := filepath.Join(c.O.BundleDir, ".distro")
				b, err := os.ReadFile(distroFile)
				if err != nil {
					return true, ".distro маркер не найден — пропуск проверки"
				}
				bundleDistro := strings.TrimSpace(string(b))
				if bundleDistro == "" {
					return true, ".distro пуст — пропуск проверки"
				}
				currentDistro := ""
				if data, err := os.ReadFile("/etc/os-release"); err == nil {
					for _, line := range strings.Split(string(data), "\n") {
						if strings.HasPrefix(line, "VERSION_CODENAME=") {
							currentDistro = strings.Trim(strings.TrimPrefix(line, "VERSION_CODENAME="), "\"")
							break
						}
					}
				}
				if currentDistro == "" {
					return true, "не удалось определить VERSION_CODENAME — пропуск"
				}
				if bundleDistro != currentDistro {
					return false, fmt.Sprintf("БАНДЛ ДЛЯ %s, СИСТЕМА — %s (!)", bundleDistro, currentDistro)
				}
				return true, fmt.Sprintf("совместимо (%s)", bundleDistro)
			},
			RunF: func(c *Ctx, w io.Writer) error {
				distroFile := filepath.Join(c.O.BundleDir, ".distro")
				b, _ := os.ReadFile(distroFile)
				bundleDistro := strings.TrimSpace(string(b))
				currentDistro := ""
				if data, err := os.ReadFile("/etc/os-release"); err == nil {
					for _, line := range strings.Split(string(data), "\n") {
						if strings.HasPrefix(line, "VERSION_CODENAME=") {
							currentDistro = strings.Trim(strings.TrimPrefix(line, "VERSION_CODENAME="), "\"")
							break
						}
					}
				}
				if bundleDistro != currentDistro {
					return fmt.Errorf(
						"БАНДЛ СОБРАН ДЛЯ %s, А СИСТЕМА — %s\n"+
							"  Установка 22.04 пакетов на 24.04 (или наоборот) приводит к kernel panic!\n"+
							"  Исправление:\n"+
							"    1. Скачайте нужный бандл (megapolos-bundle-%s.sqfs)\n"+
							"    2. ИЛИ используйте --force-compatibility (на свой страх и риск)\n"+
							"    3. ИЛИ используйте --repo-packages (пакеты из репозиториев, без бандла)",
						bundleDistro, currentDistro, currentDistro,
					)
				}
				return nil
			},
		},
		StepFunc{
			N: "bundle-debs", D: nil,
			DetectF: func(c *Ctx) (bool, string) {
				if c.O.RepoPackages {
					return true, "пакеты из репозиториев (--repo-packages)"
				}
				if c.O.BundleDir == "" || !sys.FileExists(c, c.Ex, filepath.Join(c.O.BundleDir, "debs")) {
					return true, "бандл не найден — пакеты из репозиториев/кэша"
				}
				return false, ""
			},
			RunF: func(c *Ctx, w io.Writer) error {
				fmt.Fprintf(w, "бандл-режим: dpkg -i %s/debs/*.deb (без сети)\n", c.O.BundleDir)
				// openssh-* из бандла конфликтует с версией в cloud-образе →
				// apt -f СНОСИТ openssh-server (поймано на jammy: сеть VM умирала).
				// Образ уже несёт рабочий sshd — исключаем. И --no-remove на всякий.
				shTolerant(c, w, fmt.Sprintf("cd %s/debs && ls *.deb | grep -v '^openssh' | xargs dpkg -i >/dev/null 2>&1", c.O.BundleDir))
				shTolerant(c, w, aptCmd+" install -f --no-remove")
				return nil
			},
		},
		StepFunc{
			N: "base", D: []string{"bundle-debs"},
			DetectF: func(c *Ctx) (bool, string) {
				pkgs := []string{"curl", "ca-certificates", "gnupg", "lsb-release", "git", "build-essential", "python3", "openssl"}
				if c.O.GUI && !c.O.GUIApp {
					pkgs = append(pkgs, "nginx") // nginx только для static GUI (app-режим: nginx-контейнер ноды)
				}
				for _, p := range pkgs {
					if !sys.DpkgInstalled(c, c.Ex, p) {
						return false, ""
					}
				}
				return true, "базовые пакеты уже установлены"
			},
			RunF: func(c *Ctx, w io.Writer) error {
				if c.O.AptProxy != "" {
					if err := writeFile(c, w, "/etc/apt/apt.conf.d/99megapolos-proxy", RenderAptProxy(c.O.AptProxy), 0o644, ""); err != nil {
						return err
					}
					fmt.Fprintf(w, "apt через кэш %s\n", c.O.AptProxy)
				}
				aptUpdate(c, w)
				// sshpass — ядро ходит на удалённые ноды по SSH с паролем
				// (ansible_ssh_password) — без него постановка второй ноды падает.
				pkgs := "curl ca-certificates gnupg lsb-release git build-essential python3 openssl certbot sshpass"
				if c.O.GUI && !c.O.GUIApp {
					pkgs += " nginx" // nginx только для static GUI (app-режим: nginx-контейнер ноды)
				}
				return sh(c, w, aptCmd+" install "+pkgs)
			},
		},
		StepFunc{
			N: "swap", D: nil,
			DetectF: func(c *Ctx) (bool, string) {
				if c.O.Swap == "skip" {
					return true, "отключено (--swap skip)"
				}
				if outOK(c, "swapon --show | grep -q .") {
					return true, "swap уже есть"
				}
				if c.O.Swap != "force" && !needSwap(c) {
					return true, "RAM ≥ 8G — swap не нужен"
				}
				return false, ""
			},
			RunF: func(c *Ctx, w io.Writer) error {
				if outOK(c, "swapon --show | grep -q .") {
					fmt.Fprintln(w, "swap уже есть — пропускаю")
					return nil
				}
				if c.O.Swap == "skip" {
					fmt.Fprintln(w, "swap отключён (--swap skip)")
					return nil
				}
				if c.O.Swap != "force" && !needSwap(c) {
					fmt.Fprintln(w, "RAM ≥ 8G — swap не создаю")
					return nil
				}
				if err := sh(c, w, "fallocate -l 2G /swapfile && chmod 600 /swapfile && mkswap /swapfile && swapon /swapfile"); err != nil {
					return err
				}
				return sh(c, w, "grep -q '^/swapfile' /etc/fstab || echo '/swapfile none swap sw 0 0' >> /etc/fstab")
			},
		},
		packagesStep(),
		networkLocalStep(),
		ansibleStep(),
		userStep(),
		dockerImagesStep(),
		cloneStep("megapolos-core", coreDir),
		dbStep(coreDir),
		npmStep("npm:core", coreDir, "megapolos-core", "package-lock.core.json", "install"),
		dbMigrateStep(coreDir),
		configRegistryStep(coreDir),
		coreConfigStep(coreDir),
		catalogConfigStep(coreDir),
		tokenStep(),
		coreCompatStep(),
	}
	if o.NetworkMode != "native" {
		// Docker Swarm нужен прежнему swarm-рантайму (стек/registry). В native
		// (целевая модель без Swarm) `docker swarm init` не выполняем вовсе.
		steps = append(steps, swarmStep())
	}
	if o.AddSelfNode {
		// bootstrap = платформенная оркестрация из install.ts:
		// нода → INIT → PREPARE FOR CORE → INSTALL REGISTRY → (опц.) деплой GUI-приложения
		steps = append(steps, bootstrapStep())
		// native: зафиксировать сетевой режим/пул в окружении ядра (drop-in).
		if o.NetworkMode == "native" {
			steps = append(steps, netmodeStep())
		}
	}
	if o.GUI && !o.GUIApp {
		// static GUI: клон/сборка фронта и nginx на этой машине
		steps = append(steps,
			cloneStep("megapolos-gui", guiDir),
			guiConfigStep(guiDir),
			guiNpmStep(guiDir),
			guiBuildStep(guiDir),
		)
		if o.GUITLS {
			steps = append(steps, guiTLSStep(guiDir, o.AddSelfNode))
		}
	}
	steps = append(steps, systemdStep(coreDir, guiDir, o.GUI && !o.GUIApp))
	if o.BaseDomain != "" {
		steps = append(steps, baseDomainStep())
	}
	return steps
}

// packagesStep: node18 + postgresql16 + docker + ansible (apt сериализован внутри).
func packagesStep() Step {
	nodeOK := func(c *Ctx) bool {
		v, err := out(c, "node -v 2>/dev/null | sed 's/v\\([0-9]*\\).*/\\1/'")
		if err != nil || v == "" {
			return false
		}
		var major int
		fmt.Sscanf(v, "%d", &major)
		return major >= c.O.NodeMajor
	}
	return StepFunc{
		N: "packages", D: []string{"base"},
		DetectF: func(c *Ctx) (bool, string) {
			if nodeOK(c) &&
				sys.DpkgInstalled(c, c.Ex, fmt.Sprintf("postgresql-%d", c.O.PgMajor)) &&
				dockerCEOK(c) && sys.CommandExists(c, c.Ex, "ansible") &&
				sys.DpkgInstalled(c, c.Ex, "docker-compose-v2") &&
				sys.DpkgInstalled(c, c.Ex, "python3-docker") && sys.DpkgInstalled(c, c.Ex, "python3-passlib") {
				return true, "node/postgres/docker/ansible уже на месте"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			// --- node ---
			if !nodeOK(c) {
				shTolerant(c, w, aptCmd+" install nodejs npm")
				if !nodeOK(c) {
					fmt.Fprintf(w, "в дистрибутиве старый node, ставлю NodeSource %d\n", c.O.NodeMajor)
					// distro-пакеты node 12 держат /usr/include/node/* (libnode-dev)
					// → file conflict с NodeSource, apt падает (маскируется багом
					// dpkg 1.21.1 «paste subprocess ... Broken pipe») — снимаем
					shTolerant(c, w, aptCmd+" remove libnode-dev libnode72 nodejs npm")
					if err := sh(c, w, fmt.Sprintf("curl -fsSL https://deb.nodesource.com/setup_%d.x | bash -", c.O.NodeMajor)); err != nil {
						return err
					}
					if err := sh(c, w, aptCmd+" install nodejs"); err != nil {
						return err
					}
				}
			}
			if !nodeOK(c) {
				return fmt.Errorf("node %d+ не установлен", c.O.NodeMajor)
			}
			shTolerant(c, w, "node -v && npm -v")
			// устойчивость npm к флакающей сети (root)
			for _, kv := range []string{"fetch-retries=5", "fetch-retry-mintimeout=10000", "fetch-retry-maxtimeout=120000", "fetch-timeout=600000"} {
				kv2 := strings.SplitN(kv, "=", 2)
				if err := sh(c, w, fmt.Sprintf("npm config set %s %s", kv2[0], kv2[1])); err != nil {
					return err
				}
			}
			// verdaccio — только в онлайне. С бандл-кэшем registry ОБЯЗАН быть
			// npmjs.org: ключи cacache привязаны к URL реестра, verdaccio-URL
			// в кэше нет → ENOTCACHED. А --offline (only-if-cached) вообще
			// запрещает сетевые запросы, verdaccio не поможет.
			if c.O.NpmRegistry != "" && npmOffline(c) == "" {
				if err := sh(c, w, "npm config set registry "+c.O.NpmRegistry); err != nil {
					return err
				}
				fmt.Fprintf(w, "npm через зеркало %s\n", c.O.NpmRegistry)
			} else {
				shTolerant(c, w, "npm config delete registry")
			}
			// глобальный nodemon/ts-node НЕ нужны: prod/bootstrap берут ts-node
			// из локальных node_modules core (npm run резолвит .bin)
			// --- postgresql ---
			pgPkg := fmt.Sprintf("postgresql-%d", c.O.PgMajor)
			if !sys.DpkgInstalled(c, c.Ex, pgPkg) {
				if err := sh(c, w, "install -d /usr/share/keyrings"); err != nil {
					return err
				}
				if !sys.FileExists(c, c.Ex, "/usr/share/keyrings/pgdg.gpg") {
					if err := sh(c, w, "curl -fsSL https://www.postgresql.org/media/keys/ACCC4CF8.asc | gpg --dearmor -o /usr/share/keyrings/pgdg.gpg"); err != nil {
						return err
					}
				}
				if err := sh(c, w, `echo "deb [signed-by=/usr/share/keyrings/pgdg.gpg] http://apt.postgresql.org/pub/repos/apt $(lsb_release -cs)-pgdg main" > /etc/apt/sources.list.d/pgdg.list`); err != nil {
					return err
				}
				aptUpdate(c, w)
				if err := sh(c, w, aptCmd+" install "+pgPkg); err != nil {
					return err
				}
			}
			if err := sh(c, w, "systemctl enable --now postgresql"); err != nil {
				return err
			}
			// --- docker CE (официальный repo, фиксированная версия) + ansible ---
			if err := installDockerCE(c, w); err != nil {
				return err
			}
			if !sys.CommandExists(c, c.Ex, "ansible") {
				if err := sh(c, w, aptCmd+" install ansible sshpass"); err != nil {
					return err
				}
			}
			// python-зависимости для ansible-модулей платформы (docker, htpasswd, crypto)
			if err := sh(c, w, aptCmd+" install python3-docker python3-passlib python3-cryptography python3-jsondiff python3-venv python3-pip"); err != nil {
				return err
			}
			return sh(c, w, "systemctl enable --now docker")
		},
	}
}

// Зафиксированные версии Docker Engine: 29.x с containerd-snapshotter
// периодически теряет Authorization при push (moby/moby#53340).
const (
	dockerCESeries     = "28.5.2"
	containerdIOSeries = "2.4.2"
)

func dpkgVersion(c *Ctx, pkg string) string {
	v, err := out(c, "dpkg-query -W -f='${Version}' "+pkg+" 2>/dev/null || true")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

func versionMatchesSeries(v, series string) bool {
	if v == "" {
		return false
	}
	return strings.Contains(v, ":"+series+"-") || strings.HasPrefix(v, series+"-") ||
		strings.Contains(v, series)
}

// dockerCEOK — установлен Docker CE нужной серии, compose v2 на месте.
func dockerCEOK(c *Ctx) bool {
	return sys.CommandExists(c, c.Ex, "docker") &&
		versionMatchesSeries(dpkgVersion(c, "docker-ce"), dockerCESeries) &&
		versionMatchesSeries(dpkgVersion(c, "docker-ce-cli"), dockerCESeries) &&
		versionMatchesSeries(dpkgVersion(c, "containerd.io"), containerdIOSeries) &&
		sys.DpkgInstalled(c, c.Ex, "docker-compose-v2")
}

// installDockerCE — Docker CE из официального репозитория с фиксацией версии.
// Если уже установлена другая версия docker-ce — не делаем downgrade/upgrade,
// а завершаемся ошибкой (как install-ubuntu24-deps.sh в old_fixes).
func installDockerCE(c *Ctx, w io.Writer) error {
	ceV := dpkgVersion(c, "docker-ce")
	cliV := dpkgVersion(c, "docker-ce-cli")
	containerdV := dpkgVersion(c, "containerd.io")

	if ceV != "" || cliV != "" {
		if !versionMatchesSeries(ceV, dockerCESeries) || !versionMatchesSeries(cliV, dockerCESeries) {
			return fmt.Errorf("установлен Docker другой версии: docker-ce=%s docker-ce-cli=%s; требуется %s. "+
				"Установщик не делает downgrade/upgrade — приведите версию вручную", ceV, cliV, dockerCESeries)
		}
		if containerdV != "" && !versionMatchesSeries(containerdV, containerdIOSeries) {
			return fmt.Errorf("установлен containerd.io=%s, требуется %s. "+
				"Установщик не делает downgrade/upgrade — приведите версию вручную", containerdV, containerdIOSeries)
		}
		if !dockerCEOK(c) {
			// версии совпали, но не хватает compose/containerd — доберём ниже
			fmt.Fprintf(w, "Docker CE %s уже установлен — дополняю недостающие пакеты\n", dockerCESeries)
		} else {
			fmt.Fprintf(w, "Docker CE %s уже установлен\n", dockerCESeries)
			// всё равно гарантируем hold и отсутствие конфликта compose
			shTolerant(c, w, "apt-mark hold docker-ce docker-ce-cli containerd.io >/dev/null")
			if sys.DpkgInstalled(c, c.Ex, "docker-compose-plugin") {
				shTolerant(c, w, aptCmd+" remove docker-compose-plugin")
			}
			if !sys.DpkgInstalled(c, c.Ex, "docker-compose-v2") {
				shTolerant(c, w, aptCmd+" install docker-compose-v2")
			}
			return nil
		}
	} else if sys.CommandExists(c, c.Ex, "docker") || sys.DpkgInstalled(c, c.Ex, "docker.io") {
		// конфликтующий пакет дистрибутива — снимаем перед установкой CE
		fmt.Fprintln(w, "удаляю docker.io (нужен Docker CE из официального репозитория)")
		shTolerant(c, w, aptCmd+" remove docker.io docker-compose docker-compose-v2 containerd runc")
	}

	// официальный репозиторий Docker
	if err := sh(c, w, "install -m 0755 -d /etc/apt/keyrings"); err != nil {
		return err
	}
	if !sys.FileExists(c, c.Ex, "/etc/apt/keyrings/docker.asc") {
		if err := sh(c, w, `. /etc/os-release; if [ "${ID:-ubuntu}" = "debian" ]; then `+
			`curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc; `+
			`else curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc; fi`); err != nil {
			return fmt.Errorf("ключ Docker repo: %w", err)
		}
	}
	shTolerant(c, w, "chmod a+r /etc/apt/keyrings/docker.asc")
	// sources.list формируем по фактическому дистрибутиву
	if err := sh(c, w, `. /etc/os-release; CODENAME="${VERSION_CODENAME:-}"; ID="${ID:-ubuntu}"; `+
		`if [ "$ID" = "debian" ]; then URL="https://download.docker.com/linux/debian"; else URL="https://download.docker.com/linux/ubuntu"; fi; `+
		`echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] $URL $CODENAME stable" `+
		`> /etc/apt/sources.list.d/docker.list`); err != nil {
		return err
	}
	aptUpdate(c, w)

	// подбираем доступную версию нужной серии
	pick := func(pkg, series string) string {
		s, err := out(c, fmt.Sprintf("apt-cache madison %s 2>/dev/null | awk '{print $3}' | grep -F %s | head -n1", pkg, shellQuote(series)))
		if err != nil {
			return ""
		}
		return strings.TrimSpace(s)
	}
	if ceV == "" {
		ceV = pick("docker-ce", dockerCESeries)
		if ceV == "" {
			return fmt.Errorf("в Docker repo нет docker-ce версии %s", dockerCESeries)
		}
	}
	installCeV := ceV
	if cliV == "" {
		cliV = pick("docker-ce-cli", dockerCESeries)
		if cliV == "" {
			cliV = installCeV
		}
	}
	if containerdV == "" {
		containerdV = pick("containerd.io", containerdIOSeries)
		if containerdV == "" {
			return fmt.Errorf("в Docker repo нет containerd.io версии %s", containerdIOSeries)
		}
	}
	args := []string{}
	if !versionMatchesSeries(dpkgVersion(c, "docker-ce"), dockerCESeries) {
		args = append(args, "docker-ce="+installCeV)
	}
	if !versionMatchesSeries(dpkgVersion(c, "docker-ce-cli"), dockerCESeries) {
		args = append(args, "docker-ce-cli="+cliV)
	}
	if !versionMatchesSeries(dpkgVersion(c, "containerd.io"), containerdIOSeries) {
		args = append(args, "containerd.io="+containerdV)
	}
	if len(args) > 0 {
		if err := sh(c, w, aptCmd+" install "+strings.Join(args, " ")); err != nil {
			return err
		}
	}
	if !sys.DpkgInstalled(c, c.Ex, "docker-buildx-plugin") {
		shTolerant(c, w, aptCmd+" install docker-buildx-plugin")
	}
	if err := sh(c, w, "apt-mark hold docker-ce docker-ce-cli containerd.io"); err != nil {
		return err
	}
	// docker-compose-plugin конфликтует с docker-compose-v2
	if sys.DpkgInstalled(c, c.Ex, "docker-compose-plugin") {
		fmt.Fprintln(w, "удаляю конфликтующий docker-compose-plugin (оставляю docker-compose-v2)")
		shTolerant(c, w, aptCmd+" remove docker-compose-plugin")
	}
	if !sys.DpkgInstalled(c, c.Ex, "docker-compose-v2") {
		if err := sh(c, w, aptCmd+" install docker-compose-v2"); err != nil {
			return err
		}
	}
	if !dockerCEOK(c) {
		return fmt.Errorf("Docker CE не установился в ожидаемой версии %s", dockerCESeries)
	}
	return sh(c, w, "docker --version && systemctl enable --now docker")
}

// userStep: сервисный юзер megapolos.
func userStep() Step {
	return StepFunc{
		N: "user", D: []string{"packages"},
		DetectF: func(c *Ctx) (bool, string) {
			if outOK(c, "id "+c.O.SvcUser) && sys.FileExists(c, c.Ex, "/etc/sudoers.d/90-"+c.O.SvcUser) {
				return true, "пользователь " + c.O.SvcUser + " существует"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if !outOK(c, "id "+c.O.SvcUser) {
				if err := sh(c, w, "useradd -m -s /bin/bash "+c.O.SvcUser); err != nil {
					return err
				}
			}
			home := "/home/" + c.O.SvcUser
			if err := sh(c, w, fmt.Sprintf("mkdir -p %s && chown %s:%s %s", home, c.O.SvcUser, c.O.SvcUser, home)); err != nil {
				return err
			}
			if err := sh(c, w, "usermod -aG docker "+c.O.SvcUser); err != nil {
				return err
			}
			// ansible-плейбуки ядра используют become: yes → sudo без пароля
			if err := writeFile(c, w, "/etc/sudoers.d/90-"+c.O.SvcUser, RenderSudoers(c.O.SvcUser), 0o440, ""); err != nil {
				return err
			}
			for _, kv := range []string{"fetch-retries=5", "fetch-retry-mintimeout=10000", "fetch-retry-maxtimeout=120000", "fetch-timeout=600000"} {
				kv2 := strings.SplitN(kv, "=", 2)
				if err := asSvc(c, w, fmt.Sprintf("npm config set %s %s", kv2[0], kv2[1])); err != nil {
					return err
				}
			}
			// verdaccio только онлайн (см. комментарий в packages-шаге)
			if c.O.NpmRegistry != "" && npmOffline(c) == "" {
				if err := asSvc(c, w, "npm config set registry "+c.O.NpmRegistry); err != nil {
					return err
				}
			} else {
				_ = asSvc(c, w, "npm config delete registry || true")
			}
			if c.O.BundleDir != "" {
				cache := filepath.Join(c.O.BundleDir, "npm-cache.tar.gz")
				if sys.FileExists(c, c.Ex, cache) {
					if err := asSvc(c, w, "mkdir -p "+home); err != nil {
						return err
					}
					// внутри тарбола .npm/ — распаковываем в HOME
					if err := sh(c, w, fmt.Sprintf("tar xzf %s -C %s/", cache, home)); err != nil {
						return err
					}
					if err := sh(c, w, fmt.Sprintf("chown -R %s:%s %s/.npm", c.O.SvcUser, c.O.SvcUser, home)); err != nil {
						return err
					}
				}
				// node-gyp headers: sqlite3 компилируется из исходников,
				// без кэша node-gyp качает headers с nodejs.org (виснет при мёртвой сети)
				ngCache := filepath.Join(c.O.BundleDir, "node-gyp-cache.tar.gz")
				if sys.FileExists(c, c.Ex, ngCache) {
					fmt.Fprintln(w, "бандл-режим: разворачиваю node-gyp headers")
					if err := sh(c, w, fmt.Sprintf("tar xzf %s -C %s/", ngCache, home)); err != nil {
						return err
					}
					if err := sh(c, w, fmt.Sprintf("chown -R %s:%s %s/.cache", c.O.SvcUser, c.O.SvcUser, home)); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
}

// cloneStep: клонирование core/gui (параллельная пара).
func cloneStep(repo, dir string) Step {
	return StepFunc{
		N: "clone:" + repo, D: []string{"wipe", "base", "user"},
		DetectF: func(c *Ctx) (bool, string) {
			// clone_or_pull инкрементален и быстр на зеркале — всегда выполняем,
			// но если .git уже есть, это fetch+checkout (~2с)
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			ref := c.O.CoreRef
			if repo == "megapolos-gui" {
				ref = c.O.GUIRef
			}
			return cloneOrPull(repo, ref)(c, w)
		},
	}
}

// dbMigrateStep: схема БД → соответствие текущим entities.
// Дамп в репо (install/newpostgresql.sql) отстаёт от кода (пример: repository.is_private),
// а инкрементальные миграции install/0NN-*.sql до этого не применял никто —
// mikro-orm schema:update не создаёт M2M-pivot. Теперь миграции применяет
// реестр (migrations.go); неполная схема после шага — фатальная ошибка.
func dbMigrateStep(coreDir string) StepFunc {
	return StepFunc{
		N: "db-migrate", D: []string{"db", "npm:core", "config:core"},
		// Пропускаем шаг только если (а) нет дрейфа «дамп отстаёт от entities»
		// И (б) в реестре миграций нет неприменённых. Раньше проверялся один
		// маркер (repository.is_private), из-за чего расхождения (configuration
		// .is_default, таблицы хэш-модели версий из миграции 031) проскакивали
		// и падали уже на createConfiguration / createAppVersion.
		DetectF: func(c *Ctx) (bool, string) {
			if err := verifyMigrationRegistry(c, coreDir); err != nil {
				return false, err.Error()
			}
			if err := assertSchemaSentinels(c); err != nil {
				return false, err.Error()
			}
			if pending := pendingMigrations(c); len(pending) > 0 {
				return false, "неприменённых миграций: " + strings.Join(pending, ", ")
			}
			if need, err := dbObjectsNeedOwnershipFix(c); err == nil && need {
				return false, fmt.Sprintf("объекты БД в public принадлежат не роли %s — передаю владельцу", c.O.DBUser)
			}
			return true, "схема актуальна"
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if err := verifyMigrationRegistry(c, coreDir); err != nil {
				return err
			}
			// Схему ведёт реестр версионированных миграций. Безусловный
			// mikro-orm schema:update отключён: он маскирует отсутствующие
			// миграции и может менять/удалять колонки по текущим entity.
			if c.O.SchemaUpdate {
				fmt.Fprintln(w, "WARN: --schema-update включён — выполняю mikro-orm schema:update перед миграциями")
				enumExists := fmt.Sprintf("sudo -u postgres psql -d %s -tAc \"SELECT 1 FROM pg_type t JOIN pg_namespace n ON n.oid=t.typnamespace WHERE t.typtype='e' AND t.typname='image_status' AND n.nspname='public'\" | grep -q 1", c.O.DBName)
				if outOK(c, enumExists) {
					if err := c.Ex.Run(c, sys.RunOpts{
						Cmd: fmt.Sprintf("sudo -u postgres psql -d %s -c \"ALTER TABLE image ALTER COLUMN status DROP DEFAULT\"", c.O.DBName),
					}, w); err != nil {
						fmt.Fprintf(w, "WARN: не удалось снять legacy-дефолт image.status: %v\n", err)
					}
				}
				if err := c.Ex.Run(c, sys.RunOpts{
					Cmd: "npx mikro-orm schema:update --run", Dir: coreDir, User: c.O.SvcUser,
				}, w); err != nil {
					fmt.Fprintf(w, "WARN: schema:update завершился с ошибкой (часть операций могла примениться): %v\n", err)
				}
			}
			// Инкрементальные миграции install/0NN-*.sql по реестру.
			if err := applyPendingMigrations(c, w, coreDir); err != nil {
				return fmt.Errorf("миграции схемы: %w", err)
			}
			if err := ensureDbObjectOwnership(c, w); err != nil {
				return err
			}
			return assertSchemaSentinels(c)
		},
	}
}

// dbStep: роль, БД, дамп.
func dbStep(coreDir string) StepFunc {
	return StepFunc{
		N: "db", D: []string{"packages", "clone:megapolos-core"},
		DetectF: func(c *Ctx) (bool, string) {
			if !outOK(c, fmt.Sprintf("sudo -u postgres psql -tAc \"SELECT 1 FROM pg_roles WHERE rolname='%s'\" | grep -q 1", c.O.DBUser)) {
				return false, ""
			}
			if outOK(c, fmt.Sprintf("sudo -u postgres psql -tAc \"SELECT 1 FROM pg_roles WHERE rolname='%s' AND rolsuper\" | grep -q 1", c.O.DBUser)) {
				return false, "роль БД SUPERUSER — сужаю права до CREATEDB/CREATEROLE"
			}
			if !outOK(c, fmt.Sprintf("sudo -u postgres psql -tAc \"SELECT 1 FROM pg_database WHERE datname='%s'\" | grep -q 1", c.O.DBName)) {
				return false, ""
			}
			tables, _ := out(c, fmt.Sprintf("sudo -u postgres psql -d %s -tAc \"SELECT count(*) FROM information_schema.tables WHERE table_schema='public'\"", c.O.DBName))
			if tables != "" && tables != "0" {
				return true, fmt.Sprintf("БД %s уже с %s таблицами", c.O.DBName, tables)
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			// Роль ядра: без SUPERUSER, но с CREATEDB/CREATEROLE — драйвер
			// СУБД ядра сам создаёт базы и пользователей приложений.
			// Миграции/дамп выполняются отдельно от postgres (sudo -u postgres).
			if !outOK(c, fmt.Sprintf("sudo -u postgres psql -tAc \"SELECT 1 FROM pg_roles WHERE rolname='%s'\" | grep -q 1", c.O.DBUser)) {
				if err := sh(c, w, fmt.Sprintf("sudo -u postgres psql -c \"CREATE ROLE %s LOGIN CREATEDB CREATEROLE NOSUPERUSER PASSWORD '%s'\"", c.O.DBUser, c.O.DBPass)); err != nil {
					return err
				}
			} else {
				if err := sh(c, w, fmt.Sprintf("sudo -u postgres psql -c \"ALTER ROLE %s LOGIN CREATEDB CREATEROLE NOSUPERUSER PASSWORD '%s'\"", c.O.DBUser, c.O.DBPass)); err != nil {
					return err
				}
			}
			if !outOK(c, fmt.Sprintf("sudo -u postgres psql -tAc \"SELECT 1 FROM pg_database WHERE datname='%s'\" | grep -q 1", c.O.DBName)) {
				if err := sh(c, w, fmt.Sprintf("sudo -u postgres createdb -O %s %s", c.O.DBUser, c.O.DBName)); err != nil {
					return err
				}
			}
			tables, _ := out(c, fmt.Sprintf("sudo -u postgres psql -d %s -tAc \"SELECT count(*) FROM information_schema.tables WHERE table_schema='public'\"", c.O.DBName))
			if tables == "0" || tables == "" {
				dump := filepath.Join(c.O.BundleDir, "pg", "newpostgresql.sql")
				if c.O.BundleDir == "" || !sys.FileExists(c, c.Ex, dump) {
					dump = filepath.Join(coreDir, "install", "newpostgresql.sql")
				}
				fmt.Fprintf(w, "заливаю дамп %s\n", dump)
				// дамп снят pg_dump 18: выкидываем \restrict/\unrestrict и SET transaction_timeout (PG17+)
				sed := `sed -e '/^\\restrict/d' -e '/^\\unrestrict/d' -e '/^SET transaction_timeout/d' `
				if err := sh(c, w, sed+dump+" | sudo -u postgres psql -q -d "+c.O.DBName+" >/dev/null"); err != nil {
					return err
				}
				// Снапшот содержит объекты миграций реестра — помечаем их
				// применёнными, чтобы db-migrate не пытался выполнять
				// неидемпотентные файлы (026/027/029/030/031) повторно.
				return markAllMigrationsFromDump(c, w)
			}
			fmt.Fprintf(w, "в БД уже %s таблиц, дамп не заливаю (миграции догонит db-migrate)\n", tables)
			return nil
		},
	}
}

// npmStep: npm install для core (и общая фабрика).
func npmStep(name, dir, repo, lockFile, installArgs string) Step {
	return StepFunc{
		N: name, D: []string{"clone:" + repo},
		DetectF: func(c *Ctx) (bool, string) { return shaMarkerDetect(c, dir, "") },
		RunF: func(c *Ctx, w io.Writer) error {
			// быстрый путь: готовые node_modules из бандла (registry-agnostic,
			// не зависит от ключей npm-кэша) — распаковка вместо npm install
			nmTar := filepath.Join(c.O.BundleDir, "node_modules-"+repo+".tar.gz")
			if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, nmTar) {
				fmt.Fprintf(w, "бандл: распаковываю готовые node_modules (%s)\n", repo)
				if err := sh(c, w, fmt.Sprintf("tar xzf %s -C %s && chown -R %s:%s %s/node_modules", nmTar, dir, c.O.SvcUser, c.O.SvcUser, dir)); err != nil {
					return err
				}
				writeSHAMarker(c, dir)
				return nil
			}
			// npm --offline требует package-lock.json, а в git его нет — берём из бандла
			if c.O.BundleDir != "" {
				lock := filepath.Join(dir, "package-lock.json")
				src := filepath.Join(c.O.BundleDir, lockFile)
				if !sys.FileExists(c, c.Ex, lock) && sys.FileExists(c, c.Ex, src) {
					if err := sh(c, w, fmt.Sprintf("cp %s %s && chown %s:%s %s", src, lock, c.O.SvcUser, c.O.SvcUser, lock)); err != nil {
						return err
					}
				}
			}
			if err := npmRetry(c, w, dir, "install "+npmOffline(c)); err != nil {
				return err
			}
			writeSHAMarker(c, dir)
			return nil
		},
	}
}

// guiNpmStep: конфиг GUI + npm install --force.
// guiConfigStep: public/config/config.json (server URL для браузера).
// Отдельный лёгкий шаг: смена --api-url перерендерит конфиг без npm install.
// Пишет и в build/ (то, что реально отдаёт nginx), если сборка уже есть.
// Идёт ПОСЛЕ build:gui — иначе распакованная/свежая сборка зальёт конфиг донорским.
func guiConfigStep(guiDir string) Step {
	pub := filepath.Join(guiDir, "public", "config", "config.json")
	bin := filepath.Join(guiDir, "build", "config", "config.json")
	return StepFunc{
		N: "config:gui", D: []string{"clone:megapolos-gui", "build:gui"},
		DetectF: func(c *Ctx) (bool, string) {
			want := RenderGUIConfig(c.O.APIURL)
			b, err := os.ReadFile(pub)
			if err != nil || string(b) != want {
				return false, ""
			}
			if bb, err := os.ReadFile(bin); err == nil && string(bb) != want {
				return false, ""
			}
			return true, "config.json актуален"
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if err := writeFile(c, w, pub, RenderGUIConfig(c.O.APIURL), 0o644, c.O.SvcUser+":"+c.O.SvcUser); err != nil {
				return err
			}
			if fi, err := os.Stat(filepath.Dir(bin)); err == nil && fi.IsDir() {
				if err := writeFile(c, w, bin, RenderGUIConfig(c.O.APIURL), 0o644, c.O.SvcUser+":"+c.O.SvcUser); err != nil {
					return err
				}
			}
			fmt.Fprintf(w, "GUI config: server=%s\n", c.O.APIURL)
			return nil
		},
	}
}

func guiNpmStep(guiDir string) Step {
	return StepFunc{
		N: "npm:gui", D: []string{"clone:megapolos-gui"},
		DetectF: func(c *Ctx) (bool, string) { return shaMarkerDetect(c, guiDir, "") },
		RunF: func(c *Ctx, w io.Writer) error {
			if c.O.BundleDir != "" {
				lock := filepath.Join(guiDir, "package-lock.json")
				src := filepath.Join(c.O.BundleDir, "package-lock.gui.json")
				if !sys.FileExists(c, c.Ex, lock) && sys.FileExists(c, c.Ex, src) {
					if err := sh(c, w, fmt.Sprintf("cp %s %s && chown %s:%s %s", src, lock, c.O.SvcUser, c.O.SvcUser, lock)); err != nil {
						return err
					}
				}
			}
			if err := npmRetry(c, w, guiDir, "install --force "+npmOffline(c)); err != nil {
				return err
			}
			writeSHAMarker(c, guiDir)
			return nil
		},
	}
}

// guiBuildStep: vite build. Зависит от обоих npm (RAM: build ест до 3G).
func guiBuildStep(guiDir string) Step {
	return StepFunc{
		N: "build:gui", D: []string{"npm:gui", "npm:core"},
		DetectF: func(c *Ctx) (bool, string) {
			return shaMarkerDetect(c, guiDir, filepath.Join(guiDir, "build", "index.html"))
		},
		RunF: func(c *Ctx, w io.Writer) error {
			// быстрый путь: готовая сборка GUI из бандла
			buildTar := filepath.Join(c.O.BundleDir, "gui-build.tar.gz")
			if c.O.BundleDir != "" && sys.FileExists(c, c.Ex, buildTar) {
				fmt.Fprintln(w, "бандл: распаковываю готовую сборку GUI")
				if err := sh(c, w, fmt.Sprintf("tar xzf %s -C %s && chown -R %s:%s %s/build", buildTar, guiDir, c.O.SvcUser, c.O.SvcUser, guiDir)); err != nil {
					return err
				}
				writeSHAMarker(c, guiDir)
				return nil
			}
			if err := asSvc(c, w, "cd "+guiDir+" && DISABLE_ESLINT_PLUGIN=true NODE_OPTIONS=--max-old-space-size=3072 npm run build"); err != nil {
				return err
			}
			writeSHAMarker(c, guiDir)
			return nil
		},
	}
}

// configRegistryStep: пароль существующего DockerRegistry читаем ДО рендера
// config.json (а существующий config.json приводим к паролю из БД с бэкапом).
// Ядро (SystemAppService.ensureRegistryProfile) синхронизирует учётку registry
// из config.json, поэтому пароль config и БД/htpasswd должны совпадать.
func configRegistryStep(coreDir string) Step {
	cfgPath := filepath.Join(coreDir, "config", "config.json")
	readCfgPass := func() (string, bool) {
		b, err := os.ReadFile(cfgPath)
		if err != nil {
			return "", false
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil {
			return "", false
		}
		v, _ := m["registryPassword"].(string)
		return strings.TrimSpace(v), true
	}
	dbPass := func(c *Ctx) string {
		if !psqlTrue(c, "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='docker_registry' LIMIT 1") {
			return ""
		}
		s, err := psqlQ(c, "SELECT password FROM docker_registry WHERE is_default IS TRUE AND password IS NOT NULL AND password <> '' LIMIT 1")
		if err != nil || strings.TrimSpace(s) == "" {
			s, _ = psqlQ(c, "SELECT password FROM docker_registry WHERE password IS NOT NULL AND password <> '' LIMIT 1")
		}
		return strings.TrimSpace(s)
	}
	return StepFunc{
		N: "config:registry", D: []string{"db"},
		DetectF: func(c *Ctx) (bool, string) {
			p := dbPass(c)
			if p == "" {
				return true, "существующий DockerRegistry не найден"
			}
			cfgPass, cfgExists := readCfgPass()
			if cfgExists && cfgPass == p && c.O.RegistryPassword == p {
				return true, "пароль registry совпадает с БД и config.json"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			p := dbPass(c)
			if p == "" {
				return nil
			}
			if p != c.O.RegistryPassword {
				c.O.RegistryPassword = p
				fmt.Fprintln(w, "найден существующий DockerRegistry — использую его пароль из БД")
				writeSecretFile("/root/megapolos-registry-password.txt", p, true)
			}
			cfgPass, cfgExists := readCfgPass()
			if cfgExists && cfgPass != p {
				cur, err := os.ReadFile(cfgPath)
				if err != nil {
					return err
				}
				var m map[string]any
				if err := json.Unmarshal(cur, &m); err != nil {
					return fmt.Errorf("config.json не разобран (%s): %w", cfgPath, err)
				}
				if err := sh(c, w, fmt.Sprintf("cp -p %s %s.bak", cfgPath, cfgPath)); err != nil {
					return err
				}
				m["registryPassword"] = p
				b, err := json.MarshalIndent(m, "", "  ")
				if err != nil {
					return err
				}
				if err := writeFile(c, w, cfgPath, string(b)+"\n", 0o600, c.O.SvcUser+":"+c.O.SvcUser); err != nil {
					return err
				}
				fmt.Fprintln(w, "registryPassword в config.json приведён к паролю из БД")
			}
			return nil
		},
	}
}

// coreConfigStep: config/config.json ядра (только если отсутствует).
func coreConfigStep(coreDir string) Step {
	return StepFunc{
		N: "config:core", D: []string{"clone:megapolos-core", "config:registry"},
		DetectF: func(c *Ctx) (bool, string) {
			if sys.FileExists(c, c.Ex, filepath.Join(coreDir, "config", "config.json")) {
				return true, "config.json уже есть"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			nm := c.O.NodeMetrics
			if nm.IntervalMs == 0 && nm.BatchSize == 0 && !nm.Enabled {
				nm = NodeMetricsConfig{Enabled: true, IntervalMs: 60000, BatchSize: 5}
			}
			if nm.IntervalMs <= 0 {
				nm.IntervalMs = 60000
			}
			if nm.BatchSize <= 0 {
				nm.BatchSize = 5
			}
			return writeFile(c, w, filepath.Join(coreDir, "config", "config.json"),
				RenderCoreConfigFull(CoreConfig{
					Secret: c.O.Secret, DBUser: c.O.DBUser, DBPass: c.O.DBPass, DBName: c.O.DBName,
					Debug: c.O.Debug, InternalCertificates: c.O.InternalCertificates,
					NetworkMode: c.O.NetworkMode, NetworkPool: c.O.NetworkPool,
					NodeSubnetPrefix:  c.O.NodeSubnetPrefix,
					NetworkReserved:   c.O.NetworkReserved,
					VPNPool:           c.O.VPNPool,
					VPNSubnetPrefix:   c.O.VPNSubnetPrefix,
					VPNUseVti:         c.O.VPNUseVti,
					LeaveSwarm:        c.O.LeaveSwarm,
					LeEmail:           c.O.LeEmail,
					LeStaging:         c.O.LeStaging,
					AcmeWebroot:       c.O.AcmeWebroot,
					CADir:             c.O.CADir,
					NodeMetrics:       nm,
					CatalogURL:        c.O.CatalogURL,
					CatalogServiceKey: c.O.CatalogServiceKey,
					RegistryPassword:  c.O.RegistryPassword,
					RegistryContainer: "docker-registry",
				}),
				0o600, c.O.SvcUser+":"+c.O.SvcUser)
		},
	}
}

// catalogConfigStep: досыпает адрес каталога в уже существующий config.json.
//
// DetectF шага config:core пропускает шаг, если файл есть, поэтому установки,
// сделанные до появления catalogUrl, остались с "catalogUrl": "". Здесь мы
// аккуратно правим ТОЛЬКО catalogUrl (и catalogServiceKey, если задан ключ),
// не трогая secret/connectionString и остальные поля: полная перезапись
// сломала бы живую БД (пароль роли) и токены.
func catalogConfigStep(coreDir string) Step {
	cfgPath := filepath.Join(coreDir, "config", "config.json")
	return StepFunc{
		N: "config:catalog", D: []string{"config:core"},
		DetectF: func(c *Ctx) (bool, string) {
			cur, err := os.ReadFile(cfgPath)
			if err != nil {
				return false, ""
			}
			var m map[string]any
			if err := json.Unmarshal(cur, &m); err != nil {
				// Невалидный JSON не трогаем — пусть падает/чинится иначе.
				return false, ""
			}
			v, _ := m["catalogUrl"].(string)
			if strings.TrimSpace(v) == "" {
				return false, ""
			}
			if c.O.CatalogServiceKey != "" {
				k, _ := m["catalogServiceKey"].(string)
				if k != c.O.CatalogServiceKey {
					return false, ""
				}
			}
			return true, "catalogUrl уже задан: " + v
		},
		RunF: func(c *Ctx, w io.Writer) error {
			cur, err := os.ReadFile(cfgPath)
			if err != nil {
				return err
			}
			var m map[string]any
			if err := json.Unmarshal(cur, &m); err != nil {
				return fmt.Errorf("config.json не разобран (%s): %w", cfgPath, err)
			}
			old, _ := m["catalogUrl"].(string)
			if strings.TrimSpace(old) != "" && c.O.CatalogServiceKey == "" {
				fmt.Fprintf(w, "catalogUrl уже задан (%s) — не перезаписываю\n", old)
				return nil
			}
			// Бэкап: правка рабочего конфига должна быть откатываемой.
			if err := sh(c, w, fmt.Sprintf("cp -p %s %s.bak", cfgPath, cfgPath)); err != nil {
				return err
			}
			url := c.O.CatalogURL
			if strings.TrimSpace(url) == "" {
				url = DefaultCatalogURL
			}
			if strings.TrimSpace(old) != "" {
				url = old // непустой пользовательский адрес приоритетнее
			}
			m["catalogUrl"] = url
			if c.O.CatalogServiceKey != "" {
				m["catalogServiceKey"] = c.O.CatalogServiceKey
			}
			b, err := json.MarshalIndent(m, "", "  ")
			if err != nil {
				return err
			}
			if err := writeFile(c, w, cfgPath, string(b)+"\n", 0o600, c.O.SvcUser+":"+c.O.SvcUser); err != nil {
				return err
			}
			fmt.Fprintf(w, "catalogUrl=%s\n", url)
			// Ядро читает конфиг на старте — применяем сразу.
			if outOK(c, "systemctl is-active -q megapolos-core") {
				return sh(c, w, "systemctl restart megapolos-core")
			}
			return nil
		},
	}
}

// coreCwdValid — существует ли рабочий каталог живого процесса core.
// Если каталог установки удалили под работающим core, его cwd становится
// «мертвым»: сам процесс жив, но любой дочерний (ansible и т.п.) падает с
// getcwd: No such file or directory. В этом случае core нужно перезапустить.
func coreCwdValid(c *Ctx) bool {
	pid, _ := out(c, "systemctl show megapolos-core -p MainPID --value 2>/dev/null")
	pid = strings.TrimSpace(pid)
	if pid == "" || pid == "0" {
		return false
	}
	procFi, err := os.Stat("/proc/" + pid + "/cwd")
	if err != nil {
		return false
	}
	target, err := os.Readlink("/proc/" + pid + "/cwd")
	if err != nil {
		return false
	}
	target = strings.TrimSuffix(target, " (deleted)")
	pathFi, err := os.Stat(target)
	if err != nil {
		return false
	}
	return os.SameFile(procFi, pathFi)
}

// netmodeStep: фиксирует сетевой режим и пул подсетей в systemd drop-in ядра.
// Отдельный файл (megapolos-core.service.d/netmode.conf) переживает перезапись
// основного юнита и применяется при следующем старте/рестарте ядра. Идёт ПОСЛЕ
// bootstrap: bootstrap стартует ядро, здесь мы задаём окружение для его рестарта.
func netmodeStep() Step {
	return StepFunc{
		N: "netmode", D: []string{"bootstrap"},
		DetectF: func(c *Ctx) (bool, string) {
			p := "/etc/systemd/system/megapolos-core.service.d/netmode.conf"
			cur, err := os.ReadFile(p)
			if err != nil {
				return false, ""
			}
			if string(cur) == RenderNetmodeDropin(c.O.NetworkMode, c.O.NetworkPool, c.O.NodeSubnetPrefix) &&
				outOK(c, "systemctl show megapolos-core -p Environment --value | grep -q MEGAPOLOS_NETWORK_MODE") {
				return true, "сетевой режим уже зафиксирован"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if err := sh(c, w, "mkdir -p /etc/systemd/system/megapolos-core.service.d"); err != nil {
				return err
			}
			if err := writeFile(c, w, "/etc/systemd/system/megapolos-core.service.d/netmode.conf",
				RenderNetmodeDropin(c.O.NetworkMode, c.O.NetworkPool, c.O.NodeSubnetPrefix), 0o644, ""); err != nil {
				return err
			}
			fmt.Fprintf(w, "сетевой режим ядра: %s (pool=%q, prefix=%d)\n",
				c.O.NetworkMode, c.O.NetworkPool, c.O.NodeSubnetPrefix)
			return sh(c, w, "systemctl daemon-reload && systemctl restart megapolos-core")
		},
	}
}

// systemdStep: юниты + nginx + (ре)старт.
//
// ВАЖНО: НЕ зависит от "netmode". Иначе образуется цикл
// systemd → netmode → bootstrap → token → systemd (планировщик падает с
// «внутренняя ошибка: цикл в зависимостях шагов»). Порядок такой:
// systemd поднимает ядро → token забирает токен → bootstrap выполняет
// платформенные стадии → netmode кладёт drop-in и сам рестартует ядро
// (`systemctl restart megapolos-core`), т.е. режим применяется до финального
// старта ядра по факту.
func systemdStep(coreDir, guiDir string, gui bool) Step {
	deps := []string{"npm:core", "config:core"}
	if gui {
		deps = append(deps, "build:gui")
	}
	return StepFunc{
		N: "systemd", D: deps,
		DetectF: func(c *Ctx) (bool, string) {
			unit, err1 := os.ReadFile("/etc/systemd/system/megapolos-core.service")
			if err1 != nil || string(unit) != RenderCoreUnit(coreDir) ||
				!outOK(c, "systemctl is-active -q megapolos-core") {
				return false, ""
			}
			// cwd процесса core мог исчезнуть (удалили каталог) — нужен рестарт.
			if !coreCwdValid(c) {
				return false, ""
			}
			if gui {
				site, err2 := os.ReadFile("/etc/nginx/sites-available/megapolos-gui")
				if err2 != nil || string(site) != RenderNginxSite(filepath.Join(guiDir, "build")) ||
					!outOK(c, "systemctl is-active -q nginx") {
					return false, ""
				}
			}
			return true, "юниты без изменений, сервисы активны"
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if err := writeFile(c, w, "/etc/systemd/system/megapolos-core.service", RenderCoreUnit(coreDir), 0o644, ""); err != nil {
				return err
			}
			cmd := "systemctl daemon-reload && systemctl enable --now megapolos-core && systemctl restart megapolos-core"
			if gui {
				if err := writeFile(c, w, "/etc/nginx/sites-available/megapolos-gui", RenderNginxSite(filepath.Join(guiDir, "build")), 0o644, ""); err != nil {
					return err
				}
				if err := sh(c, w, "ln -sf /etc/nginx/sites-available/megapolos-gui /etc/nginx/sites-enabled/megapolos-gui && rm -f /etc/nginx/sites-enabled/default"); err != nil {
					return err
				}
				cmd += " && systemctl enable --now nginx && systemctl restart nginx"
			}
			return sh(c, w, cmd)
		},
	}
}

var tokenRe = regexp.MustCompile(`token: '(eyJ[A-Za-z0-9_.\-]+)`)

// guiTLSStep (static GUI, legacy): HTTPS для GUI сертификатом ноды, который
// выпускает ядро (SAN содержит LAN-адрес). Локальная подпись ключом CA
// убрана: приватный ключ CA на ноде не используется.
func guiTLSStep(guiDir string, selfNode bool) Step {
	const crtPath, keyPath = "/data/nginx/ssl/megapolos-node.crt", "/data/nginx/ssl/megapolos-node.key"
	deps := []string{"token"}
	if selfNode {
		deps = []string{"bootstrap"}
	}
	return StepFunc{
		N: "gui:tls", D: deps,
		DetectF: func(c *Ctx) (bool, string) {
			if _, err := os.Stat(crtPath); err != nil {
				return false, ""
			}
			if _, err := os.Stat(keyPath); err != nil {
				return false, ""
			}
			site, err := os.ReadFile("/etc/nginx/sites-available/megapolos-gui")
			if err != nil || !strings.Contains(string(site), "4443 ssl") { // 4443 — наша схема; 80/443 занимает nginx ноды
				return false, ""
			}
			if !outOK(c, "systemctl is-active -q nginx") {
				return false, ""
			}
			return true, "HTTPS для GUI настроен (сертификат ядра)"
		},
		RunF: func(c *Ctx, w io.Writer) error {
			if !selfNode {
				return fmt.Errorf("HTTPS static GUI требует bootstrap self-ноды: сертификат GUI выпускает ядро")
			}
			if _, err := os.Stat(crtPath); err != nil {
				return fmt.Errorf("сертификат ноды не найден в %s — bootstrap/PREPARE FOR CORE не выполнен?", crtPath)
			}
			if _, err := os.Stat(keyPath); err != nil {
				return fmt.Errorf("ключ сертификата ноды не найден в %s", keyPath)
			}
			if err := writeFile(c, w, "/etc/nginx/sites-available/megapolos-gui",
				RenderNginxSiteTLS(filepath.Join(guiDir, "build"), crtPath, keyPath), 0o644, ""); err != nil {
				return err
			}
			fmt.Fprintf(w, "static GUI HTTPS использует сертификат ноды от ядра (%s)\n", crtPath)
			return sh(c, w, "nginx -t && systemctl reload nginx")
		},
	}
}

// coreCompatStep — проверка, что клонированный core поддерживает нужные
// GraphQL-запросы/мутации (systemApps/webServers/reconcileSystemApp и др.).
// Иначе установка падает уже в середине bootstrap с непонятной ошибкой.
func coreCompatStep() Step {
	return StepFunc{
		N: "core:compat", D: []string{"token"},
		DetectF: func(c *Ctx) (bool, string) { return false, "" },
		RunF: func(c *Ctx, w io.Writer) error {
			if c.O.Token == "" {
				return fmt.Errorf("core:compat: нет токена")
			}
			query := `{ __schema {
				queryType { fields { name } }
				mutationType { fields { name } }
			} }`
			data, err := apiQueryWait(c, w, c.O.Token, query, nil)
			if err != nil {
				return fmt.Errorf("core:compat: introspection: %w", err)
			}
			var parsed struct {
				Schema struct {
					QueryType struct {
						Fields []struct{ Name string } `json:"fields"`
					} `json:"queryType"`
					MutationType struct {
						Fields []struct{ Name string } `json:"fields"`
					} `json:"mutationType"`
				} `json:"__schema"`
			}
			if err := json.Unmarshal(data, &parsed); err != nil {
				return fmt.Errorf("core:compat: разбор introspection: %w", err)
			}
			have := map[string]bool{}
			for _, f := range parsed.Schema.QueryType.Fields {
				have["q:"+f.Name] = true
			}
			for _, f := range parsed.Schema.MutationType.Fields {
				have["m:"+f.Name] = true
			}
			required := []string{
				"q:systemApps", "q:systemApp", "q:webServers",
				"m:reconcileSystemApp", "m:ensureClusterDomains",
				"m:initNode", "m:prepareNodeForCore", "m:installRegistryToNode",
				"m:updateNode",
			}
			var missing []string
			for _, r := range required {
				if !have[r] {
					missing = append(missing, r[2:])
				}
			}
			if len(missing) > 0 {
				return fmt.Errorf("core несовместим с установщиком: нет GraphQL %s — обновите --core-ref", strings.Join(missing, ", "))
			}
			fmt.Fprintln(w, "совместимость core проверена (systemApps/webServers/системные стадии)")
			return nil
		},
	}
}

// tokenStep: ждём API и забираем JWT из boot-лога.
func tokenStep() Step {
	return StepFunc{
		N: "token", D: []string{"systemd", "db-migrate"},
		DetectF: func(c *Ctx) (bool, string) {
			b, err := os.ReadFile("/root/megapolos-token.txt")
			if err != nil {
				return false, ""
			}
			tok := strings.TrimSpace(string(b))
			if tok == "" {
				return false, ""
			}
			if _, err := apiQuery(c, tok, "{ __typename }", nil); err == nil {
				c.O.Token = tok
				return true, "токен из /root/megapolos-token.txt валиден"
			}
			return false, ""
		},
		RunF: func(c *Ctx, w io.Writer) error {
			fmt.Fprintln(w, "жду API на :5100 и забираю root-токен из журнала")
			var token string
			var lastErr string
			for i := 0; i < 120; i++ {
				select {
				case <-c.Done():
					return c.Err()
				default:
				}
				// На каждой итерации перечитываем journal — core может перезапуститься
				// с новым secret (wipe+resume), и тогда старый токен невалиден.
				logs, _ := out(c, "journalctl -u megapolos-core -b --no-pager 2>/dev/null")
				if m := tokenRe.FindAllStringSubmatch(logs, -1); len(m) > 0 {
					newTok := m[len(m)-1][1]
					if newTok != token {
						token = newTok
						fmt.Fprintf(w, "  токен обновлён: %s…\n", token[:20])
					}
					if _, err := apiQuery(c, token, "{ __typename }", nil); err == nil {
						break
					} else {
						lastErr = err.Error()
						if i > 0 && i%10 == 0 {
							fmt.Fprintf(w, "  [%d/120] API ещё не готов: %s\n", i, lastErr)
						}
					}
				} else {
					if i > 0 && i%10 == 0 {
						fmt.Fprintf(w, "  [%d/120] токен не найден в journal…\n", i)
					}
				}
				// Проверяем, не упал ли core (crash-loop): если process exited — ранний выход.
				if i > 0 && i%10 == 0 {
					checkLogs, _ := out(c, "systemctl is-active megapolos-core 2>/dev/null")
					if strings.TrimSpace(checkLogs) == "inactive" || strings.TrimSpace(checkLogs) == "failed" {
						lastLogs, _ := out(c, "journalctl -u megapolos-core -b --no-pager -n 30 2>/dev/null")
						fmt.Fprintf(w, "\n=== megapolos-core упал (status: %s) ===\n%s\n", strings.TrimSpace(checkLogs), lastLogs)
						return fmt.Errorf("megapolos-core не запущен (status: %s). Проверьте: journalctl -u megapolos-core -b", strings.TrimSpace(checkLogs))
					}
				}
				if i == 119 {
					lastLogs, _ := out(c, "journalctl -u megapolos-core -b --no-pager -n 30 2>/dev/null")
					fmt.Fprintf(w, "\n=== последние строки журнала megapolos-core ===\n%s\n", lastLogs)
					return fmt.Errorf("API не поднялся на :5100 за 6 минут (последняя ошибка: %s)", lastErr)
				}
				time.Sleep(3 * time.Second)
			}
			c.O.Token = token
			if err := writeFile(c, w, "/root/megapolos-token.txt", token+"\n", 0o600, ""); err != nil {
				return err
			}
			svcHome := "/home/" + c.O.SvcUser
			if err := writeFile(c, w, svcHome+"/megapolos-token.txt", token+"\n", 0o600, c.O.SvcUser+":"+c.O.SvcUser); err != nil {
				return err
			}
			return writeFile(c, w, "/etc/motd", RenderMotd(token, c.O.APIURL, guiURL(c.O)), 0o644, "")
		},
	}
}
