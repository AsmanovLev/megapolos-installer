# megapolos-installer

Установщик Megapolos (megapolos-core + megapolos-gui) — один статический Go-бинарь
с TUI (tview) и headless-режимом. Работает онлайн (GitLab-релиз `slim-latest` или
git-репозитории/кэши хоста) и полностью оффлайн (squashfs-бандл).

Оркестрация установки — нативная: установщик дёргает GraphQL ядра (нода → INIT →
PREPARE FOR CORE → INSTALL REGISTRY → сборка образа GUI → инстанс), без вызова
`ts-node install.ts`.

## Быстрый старт

Онлайн (релиз `slim-latest` в GitLab):

```bash
curl -fsSL https://gitlab.com/megapolos/megapolos-installer/-/releases/permalink/latest/downloads/install.sh | \
  sudo bash -s -- --standalone --base-domain=example.local
```

> Флаги передаются **только после `-s --`**. Лишний позиционный аргумент (например,
> имя бинаря `megapolos-installer`) недопустим: Go `flag` не разбирает флаги после
> первого не-флага, установщик завершится с ошибкой. Строковые флаги (`--swap`,
> `--self-node`) указывать через `=` (`--swap=true`), иначе съедят следующий аргумент.

Из смонтированного оффлайн-бандла:

```bash
sudo mount -o ro,loop megapolos-bundle.sqfs /mnt/megapolos-bundle
sudo /mnt/megapolos-bundle/installer                  # TUI
sudo /mnt/megapolos-bundle/installer --no-tui --yes   # headless
```

## Режимы

- TUI-визард (по умолчанию при наличии терминала): источник репо, ветки/коммиты,
  API URL, базовый домен, GUI (`app` — основной режим, `static` — legacy),
  standalone, self-node, имя/домен ноды, VPN/ACME/метрики.
- Headless: всё через флаги (`megapolos-installer --help`), env `MEGAPOLOS_*`.
- Идемпотентен: повторный прогон пропускает сделанное (с причинами skip).
- При обнаружении существующей установки — интерактивный выбор:
  1) `--resume`, 2) поменять настройки и восстановить, 3) переустановить с нуля.
  Выбор «3» без переданных флагов открывает визард (с уже отмеченными `--wipe`
  и `--reset-db`).

![Мастер установки (TUI)](docs/tui.png)

## Ключевые флаги

- `--standalone` — независимый деплой: 1 нода, GUI как приложение платформы,
  домены из `--base-domain`; для локальных доменов используются внутренние
  сертификаты Megapolos Root CA (`--internal-certificates` для публичного домена).
- `--api-url` — явный адрес API для GUI (попадает в `/config/config.json` как
  `MEGAPOLOS_SERVER`). Если не задан, используется API-домен из
  `cluster_settings` (`api.<node>.<base>` / `api.<local-root>`); fallback `:5104`
  больше не используется.
- `--base-domain` — базовый домен; домены ноды (`<node>.<base>`), API/GUI и
  registry создаются ядром через `ensureClusterDomains`. Домен GUI берётся из
  `cluster_settings` (единый источник).
- `--node-name`, `--node-domain` — имя и домен core-ноды (по умолчанию имя из
  hostname, домен `<node>.<base>`).
- `--gui-domain`, `--gui`, `--gui-app`, `--gui-tls` — домен/режим GUI. `static`
  GUI — legacy-режим (собственный nginx :8080/:4443, HTTPS сертификатом ноды от
  ядра); основной режим — `--gui-app` (приложение платформы через домен).
- `--wipe` — удалить предыдущую установку, включая системные контейнеры `nginx` и
  `docker-registry` по меткам `megapolos.system`/`megapolos_id`, и `/data/nginx`;
  `/data/registry` сохраняется. `--reset-db` — дополнительно удаляет БД, роль и
  `/data/registry`. Полный сброс запомненных настроек — `sudo rm -rf /var/lib/megapolos`.
- `--resume` — долечить; `--retry-stage=<init|prepare-for-core|install-registry>` —
  повторить одну стадию.
- `--doctor` — диагностика; `--info` — последние ansible-логи.
- `--swap=auto|force|skip`, `--self-node=true|false|auto` — строковые, через `=`.
- `--node-root-password=<пароль>` — пароль root для себя-ноды. Если не задан,
  генерируется случайный; значение сохраняется в
  `/root/megapolos-node-root-password.txt`.
- Пароль registry генерируется случайным (или берётся из существующей установки;
  можно задать `MEGAPOLOS_REGISTRY_PASSWORD`). Файл:
  `/root/megapolos-registry-password.txt`.
- `--yes --no-tui` — headless без вопросов.
- `--network-mode=native|swarm` — рантайм сети ядра. По умолчанию **native**:
  установщик **не выполняет `docker swarm init`** (Swarm в native не нужен),
  пишет `networkMode` в `config.json` и фиксирует режим в systemd drop-in ядра.
- `--network-pool=<CIDR>` + `--node-subnet-prefix=<N>` — F1: пул подсетей нод
  (напр. `--network-pool=10.99.0.0/16 --node-subnet-prefix=24`). Нужен для
  многонодового стенда: без пула обе ноды получат одну подсеть.
  Вторая нода подключается уже из интерфейса Megapolos (Add Node), не установщиком.
- `--network-reserved-subnets`, `--vpn-pool`, `--vpn-subnet-prefix`,
  `--vpn-use-vti`, `--leave-swarm` — параметры сети/overlay/VPN для core
  (`networkReservedSubnets`, `vpnPool`, `vpnSubnetPrefix`, `vpnUseVti`,
  `leaveSwarm` в `config.json`). Межнодовый overlay/VPN и `br_netfilter`/iptables
  применяет ядро при `updateNode`; установщик настраивает параметры и первую
  (core) ноду.
- `--network-local-cidr=<ip[/prefix]>` — локальный адрес ноды для сети между
  нодами (если маска не указана, предполагается `/24`). При заданном адресе
  установщик создаёт `/etc/netplan/60-megapolos-lan.yaml` с маркером
  `Managed by Megapolos`, настраивает интерфейс и использует этот адрес как
  `node.localAddress`/`dbms.host`.
- `--network-local-interface=<auto|ens6>` — интерфейс локальной сети; `auto`
  выбирает интерфейс с уже настроенным IP или единственный свободный физический
  ethernet (кроме default-маршрута).
- `--manage-local-network=true|false` — управлять ли netplan-файлом; по
  умолчанию `true`, если задан `--network-local-cidr`. Ручной файл без маркера
  не перезаписывается и не удаляется при `--wipe`.
- `--le-email`, `--le-staging`, `--acme-webroot`, `--ca-dir` — ACME/CA ядра.
- `--node-metrics`, `--node-metrics-interval`, `--node-metrics-batch` — сбор
  метрик нод (`nodeMetrics` в `config.json`).
- `--schema-update` — контролируемый `mikro-orm schema:update` перед миграциями
  (по умолчанию схема применяется только реестром миграций `install/0NN-*.sql`).
- Docker Engine ставится как Docker CE фиксированной версии `28.5.2`
  (`containerd.io 2.4.2`, `docker-buildx-plugin`) из официального репозитория с
  `apt-mark hold`; `docker-compose-v2` остаётся, конфликтующий
  `docker-compose-plugin` удаляется.

  **Требования к пулу** (иначе прогон остановится на проверке H11):

  1. Пул не должен пересекаться ни с одной LAN-сетью **любой** ноды кластера,
     ни с `172.16.0.0/12` (диапазон Docker по умолчанию), ни с
     `networkReservedSubnets`. Проверить на ноде до установки:
     ```bash
     ip -o -4 route show table all | grep -vE '^(default|broadcast|local)'
     ```
  2. При заданном пуле поле `Network subnet` у ноды в GUI оставляют **пустым** —
     подсеть выделяется автоматически (`/nodeSubnetPrefix` внутри пула) и
     записывается в `node.network_subnet`. Заполненное поле имеет приоритет
     над пулом.
  3. Смена пула на уже установленном стенде требует: очистить
     `node.network_subnet` (иначе прежняя подсеть сохранится), удалить сеть
     (`docker network rm megapolos`) и выполнить `Update` ноды — IPAM
     существующей docker-сети сам не меняется.

Настройки прогона (включая секреты для восстановления) сохраняются в
`/var/lib/megapolos/installer.cfg` и подхватываются при `--resume`; явные
CLI-флаги имеют приоритет.

## Сертификаты и API

- Сертификат издателя выбирается по домену и флагу `--internal-certificates`:
  локальные/приватные домены и offline-кластер подписывает единый Megapolos Root
  CA, публичные — Let's Encrypt (staging через `--le-staging`). Приватный ключ CA
  остаётся на ядре; на ноды передаётся только готовый сертификат ноды.
- CA скачивается с ядра: `GET /api/ca/download` (через API-домен
  `https://api.<node>.<base>/api/ca/download` или локально
  `http://<ip>:5100/api/ca/download`). Установщик печатает ссылку и пишет её в
  `/etc/motd`.
- Импорт CA в доверенные:
  - Debian/Ubuntu: `sudo cp megapolos-root-ca.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates`
  - RHEL/Fedora: `sudo cp megapolos-root-ca.crt /etc/pki/ca-trust/source/anchors/ && sudo update-ca-trust`
  - Windows: `certmgr.msc` → «Доверенные корневые центры сертификации» → Импорт.
  - macOS: Keychain Access → System → Always Trust.
  - Firefox хранит собственный стор сертификатов.

## Сборка

Go не нужен на хосте — сборка в контейнере (podman, fallback docker):

```bash
podman run --rm -v .:/src:Z -v ./vm/cache/gomod:/go/pkg/mod:Z -w /src \
  golang:1.24-bookworm bash -c 'CGO_ENABLED=0 go build -o megapolos-installer .'
```

Релизная сборка (amd64, stripped):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o megapolos-installer .
```

Тесты: `CGO_ENABLED=0 go vet ./... && CGO_ENABLED=0 go test ./...`.

## Оффлайн-бандл (squashfs)

```bash
./vm/make-bundle.sh 2222          # из установленной VM (ssh-порт)
./vm/make-bundle-docker.sh        # из Dockerfile, без VM-донора
```

Получается `bundle/megapolos-bundle.sqfs` (~650M): debs, npm-кэши, git-репо,
дамп БД, node-gyp кэш, lock-файлы, сам бинарь.

## Тестовые VM (QEMU/KVM)

```bash
./vm/host-services.sh start       # http :8000 (зеркало), apt-cacher :3142, verdaccio :4873
./vm/create-vm.sh demo            # user-net (пробросы портов)
./vm/create-vm.sh lan --net bridge  # bridge в LAN (свой IP из DHCP)
./vm/vm.sh demo start|stop|ssh|reset|status|log
./vm/e2e.sh test2 --offline       # E2E: reset → install → ассерты
```

## Развёртывание в изолированном контуре (КИИ)

Бандл самодостаточен: платформа + деплой приложений без единого внешнего запроса.

1. Перенести `bundle/megapolos-bundle.sqfs` (~1G) на целевую машину.
2. Выполнить:
   ```bash
   sudo mount -o ro,loop megapolos-bundle.sqfs /mnt/megapolos-bundle
   sudo /mnt/megapolos-bundle/installer                 # TUI
   # или без вопросов:
   sudo /mnt/megapolos-bundle/installer --no-tui --yes --standalone --base-domain=<домен>
   ```
3. GUI: `https://<gui-домен из cluster_settings>/` (обычно
   `https://gui.<node>.<домен>/`), API — `https://api.<node>.<домен>/`, токен в
   `/root/megapolos-token.txt`. Nginx (`nginx`) и registry (`docker-registry`)
   поднимаются ядром как системные приложения, а не установщиком вручную.

Требования к целевой: **Ubuntu 22.04/24.04 amd64**, root, systemd.
- с GUI: ≥ 4 ГБ RAM, ≥ 15 ГБ диска;
- без GUI (`--gui=false`): ≥ 2 ГБ RAM, ≥ 10 ГБ.

После установки:
- **DNS**: wildcard-запись `*.<домен> → <ip>` во внутреннем DNS (или `/etc/hosts`
  на клиентах). Без DNS домены не резолвятся.
- **CA**: сертификаты self-signed от Megapolos Root CA — скачать (см. «Сертификаты
  и API») и импортировать в доверенные на клиентах.
- **Образы приложений**: базовые (`node:18`, `busybox:1.35`, `nginx:latest`,
  `registry:2`, `httpd:2`) уже в бандле — сборка приложений и системные
  приложения в контуре работают.

## Структура

- `main.go`, `internal/` — Go-установщик (steps DAG-runner, tview TUI, sys exec)
- `vm/` — инфраструктура тестовых VM и хост-сервисов
- `bundle/` — Dockerfile и скрипты сборки бандла (артефакты в .gitignore)
- `install/` — bootstrap.sh (однострочник) + legacy bash-установщик (справочно)

Исходники core/gui ожидаются в соседнем каталоге `../megapolos/{megapolos-core,megapolos-gui}`
(нужны host-services для git-зеркала и make-bundle для бандла).

## Почему оркестрация нативная (GraphQL), а не вызов install.ts

Ранее bootstrap выполнял `ts-node install.ts` из megapolos-core. Сейчас установщик
повторяет ту же цепочку напрямую через GraphQL ядра (`internal/steps/bootstrap.go`):
нода (get-or-create) → `init` → `prepareForCore` → `installRegistry` → сборка образа
GUI (poll статуса) → `createConfiguratedInstance`.

1. **Node.js в системе всё равно обязателен** — ядро Node-приложение; экономии нет.
2. **Контракт GraphQL стабильнее внутренностей install.ts**: держим узкий набор
   мутаций/запросов, а не копию тысяч строк, которую upstream правит регулярно.
3. **Меньше расхождений в рантайме**: get-or-create, ожидание статусов ноды и
   сборки образа явно реализованы и логируются в Go.
4. Монолит оправдан там, где это наш код: детект пакетов, оффлайн-бандл,
   идемпотентность, TUI.
