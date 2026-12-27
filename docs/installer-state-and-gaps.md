# Инсталлятор Megapolos: текущее состояние и оставшиеся доработки

Документ фиксирует состояние `megapolos-installer` после слияния ветки
`node_update` в `main` (коммит `fb76bcd`) и список того, что ещё нужно
привести в соответствие с текущей версией `megapolos-core`, включая
системные приложения `registry` и `ingress` (миграция `046`).

Все адреса, домены и имена — примеры/плейсхолдеры.

---

## 1. Как устроен инсталлятор сейчас

Один статический Go-бинарь:

- TUI (`tview`) и headless-режим;
- онлайн-установка (GitLab-релиз, git-репозитории) и оффлайн-бандл (squashfs);
- установка как DAG шагов с маркерами идемпотентности, `--resume`,
  `--retry-stage`, `--doctor`, `--wipe`;
- оркестрация платформы — через GraphQL ядра, без вызова `ts-node install.ts`.

### Основные шаги

1. Preflight/doctor: ОС, ресурсы, существующая установка, выбор режима.
2. Bundle: проверка совместимости, установка deb-пакетов.
3. Базовые пакеты: git, python3, openssl, certbot, sshpass, nginx (static GUI).
4. Swap при RAM < 8G (если не отключено).
5. Packages: Node 18, PostgreSQL 16 (PGDG), Docker, Ansible, python-зависимости.
6. Сервисный пользователь и sudoers.
7. Предзагрузка docker-образов.
8. Клонирование `megapolos-core` и `megapolos-gui`.
9. БД: роль, база, заливка `install/newpostgresql.sql` в пустую БД.
10. npm install (или распаковка `node_modules` из бандла).
11. db-migrate: `mikro-orm schema:update --run`, затем реестр миграций
    (`026–048`, включая системные приложения `046`, overlay `047` и
    очистку `outer_port` у доменных портов `048`).
12. `config/config.json` ядра + systemd drop-in сетевого режима.
13. systemd + nginx (static GUI) либо TLS-сертификат GUI.
14. Получение JWT из boot-лога.
15. Bootstrap через GraphQL:
    - зона по умолчанию;
    - нода `localhost`;
    - registry-профиль по умолчанию (`DockerRegistry`);
    - `ensureClusterDomains`;
    - `initNode` → `prepareNodeForCore` → `installRegistryToNode`;
      реальные `nginx`/`docker-registry` создаёт и сопровождает ядро
      (`SystemAppService`, системные приложения `ingress`/`registry`);
    - параллельно — `Dbms` и системное приложение;
    - опционально — сборка GUI-образа, `createAppVersion`,
      `createConfiguratedInstance`, `updateNode`;
    - проверка системных приложений через GraphQL
      `systemApps`/`webServers` и Docker-метки `megapolos.system`.

### Артефакты

- `/opt/megapolos/megapolos-core`, `/opt/megapolos/megapolos-gui`;
- `config/config.json` ядра;
- `/etc/systemd/system/megapolos-core.service`;
- `/etc/systemd/system/megapolos-core.service.d/netmode.conf`;
- nginx-конфиг GUI;
- `/var/lib/megapolos/installer.cfg` (параметры и секреты для `--resume`);
- `/root/megapolos-token.txt`;
- `/root/megapolos-node-root-password.txt`;
- `/root/megapolos-registry-password.txt`;
- системные приложения в БД: `app.system_unique_key = registry|ingress`,
  инстансы/контейнеры `megapolos-registry`/`megapolos-ingress`, строки
  `docker_registry` и `web_server`, привязанные к контейнерам/нодам;
- Docker-контейнеры `docker-registry` и `nginx` (на каждой ноде) с метками
  `megapolos`, `megapolos.managed`, `megapolos.system=true`,
  `megapolos.system.key`, `megapolos_id=<container.id>`.

---

## 1.1. Полный целевой процесс установки

Ниже описан полный процесс, который должен выполнять установщик после
закрытия пунктов из раздела 3. Пометка **«план»** означает, что поведение
ещё не реализовано и должно появиться в рамках доработок.

### Этап 0. Запуск, выбор режима и предварительные проверки

1. Пользователь запускает `megapolos-installer`:
   - TUI при наличии терминала;
   - либо headless `--no-tui --yes` с флагами/`MEGAPOLOS_*`.
2. Установщик определяет параметры:
   - источник кода (`bundle`, `gitlab`, локальное зеркало, custom);
   - ревизии `core-ref`/`gui-ref`;
   - режим GUI: без GUI, GUI-приложение (`--gui-app`, основной режим),
     static GUI (legacy);
   - `--standalone`: одна нода + GUI-приложение + домены из `--base-domain`;
   - режим сети: `native` (по умолчанию) или `swarm`;
   - `--network-mode`, `--network-pool`, `--node-subnet-prefix`;
   - self-node (`--self-node`), базовый домен, API URL, каталог приложений,
     внутренние сертификаты, swap;
   - `--wipe`, `--reset-db`, `--resume`, `--retry-stage`.
3. Проверяется окружение:
   - root-права, ОС, архитектура, hostname, LAN IP;
   - наличие предыдущей установки и состояние `/var/lib/megapolos/installer.cfg`;
   - доступность портов и ресурсов;
   - при существующей установке предлагается `--resume` / изменить настройки /
     переустановить с `--wipe` (и при необходимости `--reset-db`).
4. Секреты:
   - загружаются из `installer.cfg`/явных флагов, недостающие генерируются:
     `secret` ядра, пароль роли PostgreSQL, пароль registry, root-пароль
     self-ноды;
   - сразу сохраняются в `/root/megapolos-node-root-password.txt`,
     `/root/megapolos-registry-password.txt`, а в конце — в
     `/var/lib/megapolos/installer.cfg`;
   - **план:** пароль существующего `DockerRegistry` читается до рендера
     `config.json`, чтобы не расходиться с фактическим htpasswd.
5. Строится DAG шагов; независимые шаги выполняются параллельно (`--jobs`),
   для каждого шага доступен `Detect()`, чтобы повторный запуск пропускал уже
   сделанное.

### Этап 1. Очистка (опционально) и подготовка ОС

1. **`wipe`** (если задан):
   - остановить и отключить `megapolos-core.service`, удалить unit;
   - убрать legacy nginx-конфиги;
   - удалить Megapolos-контейнеры, **план:** включая системные
     `nginx`/`docker-registry` по меткам `megapolos.system=true`/
     `megapolos_id`;
   - удалить каталог установки `/opt/megapolos` и маркеры стадий;
   - при `--reset-db` удалить БД и роль PostgreSQL;
   - очистить/сохранить секреты согласно выбранному режиму.
2. **`compat`**: проверить соответствие distro бандла и системы; при
   несовпадении — ошибка, либо `--force-compatibility`/`--repo-packages`.
3. **`bundle-debs`**: в оффлайн-режиме установить deb-пакеты из бандла
   (кроме конфликтующих `openssh-*`) и добить зависимости через `apt -f`.
4. **`base`**:
   - при необходимости настроить apt-прокси;
   - `apt update`;
   - поставить базовые пакеты: `curl`, `ca-certificates`, `gnupg`,
     `lsb-release`, `git`, `build-essential`, `python3`, `openssl`,
     `certbot`, `sshpass`; `nginx` — только для legacy static GUI.
5. **`swap`**: при RAM < 8G (или `--swap=force`) создать `/swapfile` 2G и
   прописать в `/etc/fstab`; при `--swap=skip` не трогать.
6. **`packages`**:
   - Node.js 18 (дистрибутив/NodeSource) и npm;
   - PostgreSQL 16 из PGDG, `systemctl enable --now postgresql`;
   - **план:** Docker CE из официального repo с фиксированной версией,
     `apt-mark hold`, проверкой версии и обработкой конфликта compose-пакетов
     вместо текущего `docker.io`;
   - python-зависимости Ansible/Docker;
   - `ansible`/`ansible-core >= 2.14` (при необходимости venv
     `/opt/ansible-venv`), коллекция `community.docker`.
7. **`user`**: создать сервисного пользователя `megapolos`, sudoers без
   пароля, добавить в группу docker, настроить npm (включая оффлайн-кэш и
   node-gyp headers из бандла).

### Этап 2. Исходники, образы и код

1. **Резолв источника**: бандл → локальное зеркало → GitLab/custom.
2. **`clone:megapolos-core` / `clone:megapolos-gui`**:
   - клонировать/обновить репозитории в `/opt/megapolos/...`;
   - checkout/rebase на выбранные `core-ref`/`gui-ref`;
   - выставить ownership и `safe.directory`.
3. **`docker-images`**:
   - гарантировать наличие `registry:2`, `nginx:latest`, `node:18`,
     `busybox:1.35`; **план:** добавить `httpd:2` для htpasswd registry;
   - оффлайн — `docker load` из `bundle/docker/*.tar.gz`, онлайн — `docker pull`.
4. **`swarm`** — только для `--network-mode=swarm`; в native
   `docker swarm init` не выполняется.

### Этап 3. База данных, зависимости и конфигурация ядра

1. **`db`**:
   - создать роль и БД при отсутствии (в плане — сузить права роли с
     `SUPERUSER` до минимально необходимых и отделить роль приложений);
   - если БД пустая — залить `install/newpostgresql.sql`, предварительно
     вычистив pg_dump 18-команды (`\restrict`, `\unrestrict`,
     `transaction_timeout`);
   - отметить объекты дампа в таблице миграций (`source=dump`);
   - непустую БД не перезаливать.
2. **`npm:core`**: `npm install` (или распаковка готового `node_modules` из
   бандла), ретраи с очисткой при сбое, маркер commit SHA.
3. **`db-migrate`**:
   - снять legacy-дефолт `image.status` при необходимости;
   - **план:** ограничить/убрать безусловный `schema:update`;
   - применить неприменённые миграции из реестра по порядку, с сентинелами
     и таблицей `megapolos_schema_migration`;
   - **план:** реестр покрывает `026–048` (включая системные приложения
     `046`, overlay `047`, очистку `outer_port` `048`);
   - unknown-миграции и расхождение реестра с `install/0*.sql` должны
     останавливать установку;
   - финальная проверка ожидаемых таблиц/колонок.
4. **`config:core`**: если `config.json` отсутствует, создать его (0600):
   - `secret`, `connectionString`, `registryHost/User/Password`,
     **план:** `registryContainer: "docker-registry"`;
   - `useInternalCertificates`, `networkMode`, `networkSubnet`,
     `networkPool`, `nodeSubnetPrefix`;
   - `catalogUrl`, `catalogServiceKey`, `debug`, `publicSchema`,
     `allowUnauthorized`, `noRoot`;
   - **план:** остальные актуальные поля (`leaveSwarm`, ACME, CA, VPN,
     `nodeMetrics`).
5. **`config:catalog`**: аккуратно дозаписать `catalogUrl`/
   `catalogServiceKey` в существующий `config.json` с бэкапом и перезапуском
   ядра, не перетирая секреты и строку подключения.

### Этап 4. Запуск ядра и получение доступа

1. **`systemd`**:
   - отрендерить `megapolos-core.service` (рабочая директория, `npm run prod`,
     `Restart=on-failure`);
   - **план:** `After=...`, `Wants=postgresql.service` вместо
     `Requires=postgresql.service`;
   - `systemctl daemon-reload`, `enable --now`, `restart`;
   - для legacy static GUI поднять отдельный nginx-сайт.
2. **`token`**:
   - дождаться API на `127.0.0.1:5100`, читая journal на JWT;
   - проверить токен через GraphQL `{ __typename }`;
   - сохранить `/root/megapolos-token.txt`, токен сервисному пользователю;
   - записать `/etc/motd` со ссылками, токеном и GUI;
   - при crash-loop ядра завершиться с диагностикой.

### Этап 5. Платформенный bootstrap через GraphQL

Выполняется после получения токена; все операции идемпотентны.

1. **SSH для self-ноды**: задать root-пароль, включить
   `PermitRootLogin`/`PasswordAuthentication`, перезагрузить sshd.
2. **Домены и зона**:
   - **план:** создавать базовый домен с правильной областью/публичностью
     (или не создавать вручную, отдав `ensureClusterDomains`);
   - создать/get-or-create зону `Default`;
   - создать/get-or-create ноду `localhost`; **план:** имя/домен ноды из
     `--node-name`/`--node-domain`/hostname, обновлять `localAddress`;
   - создать/get-or-create профиль `DockerRegistry` по умолчанию
     (`user: megapolos`, пароль из секретов/существующей БД, `port: 443`);
   - `ensureClusterDomains`: корневые/local/global домены, домены нод,
     `api.*`, `gui.*`, домены registry как сущности `Domain`.
3. **Цепочка стадий ноды (последовательно):**
   - **INIT** (`initNode`): ansible `init.yml` — каталоги, CA/сертификаты
     ноды, сеть/подсеть/overlay, Docker API, подготовка nginx; ядро через
     `SystemAppService` создаёт/усыновляет системное приложение `ingress` и
     контейнер `nginx`; проверка артефактов и health **план:** по
     `systemApps`/`webServers` и меткам, а не только по имени контейнера;
   - **PREPARE FOR CORE** (`prepareNodeForCore`): ansible `core.yml` —
     `core.conf`, API-виртхосты, Docker API vhost, сертификаты от ядра,
     `syncIngress`; проверка наличия `core.conf` и `nginx -t`;
   - **INSTALL REGISTRY** (`installRegistryToNode`): ядро через
     `SystemAppService.syncRegistry` создаёт/обновляет системное приложение
     `registry` и контейнер `docker-registry` (host-network
     `127.0.0.1:5000`, тома `/data/registry/*`, env, фиксированные метки
     `megapolos.system.key=registry`, `megapolos_id`, htpasswd через
     `httpd:2`), рендерит registry-vhost и проверяет health;
     **план:** артефакт стадии — контейнер с меткой и `systemApp.health`,
     а не файл `/data/registry/docker-compose.yml`.
4. **DBMS (параллельно/по плану до init):**
   - создать запись `Dbms` с `host` = `localAddress` ноды, а не `localhost`;
   - создать приложение DBMS с `infrastructureType: DatabaseSystem` без
     расчёта на `system: true`;
   - после `initNode`/`updateNode` выполнить reconcile СУБД, чтобы
     применились `listen_addresses`, `pg_hba` для адресов нод и `dbms.host`;
   - **план:** всегда завершать установку `updateNode(init:false)`, даже без
     GUI, чтобы БД и системные приложения были согласованы.
5. **GUI-приложение (режим `--gui-app`):**
   - создать repo/app `megapolos-gui` (обычное приложение, без
     `system: true`);
   - создать образ на `gui-ref`, запустить `buildImage`, дождаться
     статуса `Built` (до 30 минут, polling);
   - обеспечить base/root domain для конфигурации;
   - создать configuration, app version, configurated instance с
     контейнером `megapolos-gui`;
   - **план:** порт GUI без `outerPort: 3000` (домен → nginx →
     `container_ip:inner_port`), API URL только из `cluster_settings`
     (без fallback `:5104`), TLS-сертификат на домен выпускает ядро;
   - `updateNode` для деплоя контейнера.
6. **Static GUI (legacy, если выбран):**
   - клонировать `megapolos-gui`, настроить `config.json`, `npm install`,
     `vite build`;
   - **план:** убрать локальную подпись GUI-сертификата ключом CA,
     использовать домен/сертификат ядра; режим явно помечен как legacy.
7. **Сетевой drop-in (`netmode`)** для native:
   - записать `/etc/systemd/system/megapolos-core.service.d/netmode.conf` с
     `MEGAPOLOS_NETWORK_MODE`, `MEGAPOLOS_NETWORK_POOL`,
     `MEGAPOLOS_NODE_SUBNET_PREFIX`;
   - `daemon-reload` и перезапуск ядра, чтобы режим применился до
     финального состояния.
8. **Финальная проверка и применение:**
   - **план:** выполнить `updateNode(init:false)` для ядра, чтобы
     `SystemAppService.syncNode` синхронизировал `ingress`/`registry` и
     пользовательские контейнеры;
   - проверить `systemApps` (`registry`, `ingress` — `healthy`),
     `webServers`, наличие меток `megapolos_id`/`megapolos.system`,
     отсутствие удаления системных контейнеров generic-prune'ом;
   - при необходимости вызвать `reconcileSystemApp`.

### Этап 6. Завершение установки

1. Сохранить конфигурацию запуска и секреты в
   `/var/lib/megapolos/installer.cfg` и `/root/megapolos-*.txt`.
2. Записать `/etc/motd` и вывести сводку:
   - GUI URL, API URL, каталог, ссылка на CA, домен;
   - токен, root-пароль ноды, пароль registry (файлы и/или значения).
3. Вывести подсказки по проверке: `systemctl status megapolos-core`,
   `journalctl -u megapolos-core -f`, `megapolos-installer --doctor`.

### Сопутствующие сценарии

- **`--doctor`** — диагностика без изменений: сервисы, стадии и артефакты,
  конфиги, порты, миграции, API, **план:** `systemApps`/`webServers`,
  `dbms.host`, `pg_hba`, домены, overlay/маршруты, системные контейнеры.
- **`--info`** — последние ansible-логи через API/лог ядра.
- **`--resume`** — повторить установку, пропуская шаги с валидными
  артефактами/маркерами; при сломанной стадии автоматически предлагает
  `--retry-stage`.
- **`--retry-stage=<init|prepare-for-core|install-registry>`** — выполнить
  только выбранную стадию ноды.
- **`--wipe` / `--reset-db`** — полный или частичный сброс; с учётом
  системных приложений должен очищать и `nginx`/`docker-registry` по меткам,
  а также связанные данные/тома согласно выбранному режиму.

### Идемпотентность и обработка ошибок

- каждый шаг имеет `Detect()` и понятную причину пропуска;
- стадии ноды дополнительно используют маркеры
  `/var/lib/megapolos/stage-*.done`;
- npm/build привязаны к commit SHA через `.megapolos-sha`;
- ошибка шага останавливает DAG, выводит подсказку по логам и допускает
  повтор через `--resume`/`--retry-stage`;
- тяжёлые GraphQL-мутации (`updateNode`, `createConfiguratedInstance`)
  выполняются с длинным таймаутом без автоматического повтора, чтобы не
  накладывать ansible-прогоны.

---

## 2. Что уже приведено в соответствие

### Секреты

- Root-пароль себя-ноды больше не `megapolos`:
  - генерируется случайным, если не задан;
  - можно задать `--node-root-password` / `MEGAPOLOS_NODE_ROOT_PASSWORD`;
  - сохраняется в `installer.cfg` и `/root/megapolos-node-root-password.txt`.
- Пароль registry больше не `megapolos/megapolos`:
  - генерируется случайным (48 hex);
  - используется в `config.json` и `createDockerRegistry`;
  - для существующего registry берётся текущий пароль;
  - можно задать `MEGAPOLOS_REGISTRY_PASSWORD`;
  - сохраняется в `/root/megapolos-registry-password.txt`.

### Сертификаты и домены

- `devMode` заменён на актуальную модель `useInternalCertificates`:
  - TUI, `config.json`, сообщения, standalone-дефолты;
  - сертификат выбирается по `isPublic` домена и явному флагу.
- API-домен для GUI берётся из `ClusterSettings` (`global → local`),
  с fallback на прежний вариант.
- Есть зоны, домены нод, локальный/глобальный корни, registry как сущности.

### Сеть

- native-режим по умолчанию, без `docker swarm init`;
- поддержаны `--network-mode`, `--network-pool`, `--node-subnet-prefix`;
- сетевой режим и пул фиксируются в systemd drop-in ядра.

### Миграции

- Реестр миграций покрывает `026–044`;
- дамп `install/newpostgresql.sql` заливается только в пустую БД;
- после дампа миграции помечаются применёнными.

### Проверки

- `go test ./...` — проходит;
- `go vet ./...` — без замечаний.

---

## 3. Оставшиеся недоработки

### P0 — ломают текущую архитектуру

#### 3.1. `Requires=postgresql.service` в юните ядра

Файл: `internal/steps/render.go`.

```ini
Requires=postgresql.service
```

При рестарте PostgreSQL systemd останавливает `megapolos-core`. Это уже
приводило к обрыву reconcile СУБД и незакрытым логам.

Нужно:

```ini
After=network-online.target postgresql.service docker.service
Wants=postgresql.service
```

без `Requires`.

#### 3.2. Нет миграций `045–048`

Реестр миграций заканчивается на `044`. В core уже есть:

- `045-add-dbms-config-hash.sql` — `dbms.config_hash`;
- `046-system-applications.sql` — `app.system_unique_key`, `container.docker_name/
  network_mode/restart_policy/command/privileged/labels/healthcheck/spec_hash`,
  `container_volume.is_read_only`, `web_server.node_id/config_hash/health_status/
  last_error/docker_api_port`, `docker_registry.config_hash/health_status/last_error`,
  расширенный `infrastructure_type`, сброс legacy `system=true` без ключа;
- `047-inter-node-overlay.sql` — `network_overlay`, VTEP-поля ноды,
  `inner_network_connection.to_container_port_id`, чистка `outer_port` у доменов;
- `048-zero-domain-outer-ports.sql` — повторная очистка `outer_port` у
  портов/контейнеров с доменом.

Отсутствие `046` — блокер для новой архитектуры: без неё `SystemAppService`
не сможет создать `megapolos-registry`/`megapolos-ingress` (нет
`system_unique_key`, полей контейнера, `web_server.node_id`, профилей
health/specHash), а `adoptAll`/`syncNode` будут падать или работать на
старой схеме.

Нужно:

- добавить 045–048 в реестр с сентинелами и `ExpectTable/ExpectColumn`;
- добавить CI-проверку, что набор `install/0*.sql` в core совпадает
  с реестром установщика;
- unknown-миграции должны останавливать установку, а не игнорироваться.

#### 3.3. Гонка при создании `Dbms` и `host=localhost`

Файл: `internal/steps/bootstrap.go`.

- `nodeChain` (init/prepare/registry) и `dbmsChain` запускаются параллельно;
- `dbmsChain` создаёт `Dbms` с `host: "localhost"`.

Ядро на `initNode` пытается делать reconcile СУБД, но если `Dbms` ещё нет —
reconcile ничего не делает.

Если GUI отключён или используется static GUI, финального `updateNode` нет,
поэтому:

- `dbms.host` остаётся `localhost`;
- `listen_addresses` и `pg_hba` для адресов нод не настраиваются;
- вторая нода не сможет подключиться к БД.

Нужно:

- создавать `Dbms` до `initNode` либо явно вызывать reconcile после
  `dbmsChain`;
- всегда завершать установку `updateNode(init:false)`, независимо от GUI;
- сразу писать `dbms.host` = `localAddress` ноды.

#### 3.4. Docker ставится не тот и без фиксации версии

Файл: `internal/steps/all.go`.

```text
apt install docker.io docker-compose-v2 ansible sshpass
```

Проблемы:

- ставится `docker.io` из дистрибутива, а не Docker CE;
- версия не фиксируется;
- нет `apt-mark hold`;
- нет проверки минимальной версии;
- на машине с уже установленным `docker-ce` возможен конфликт с `docker.io`.

При этом `install/install.sh` в core ставит `docker-ce`, `docker-ce-cli`,
`containerd.io`, `docker-compose-plugin`. Нужно привести установщик к тому же
варианту: Docker CE из официального repo, фиксированная версия, hold,
проверка версии и upgrade-путь.

#### 3.5. Нода называется `localhost`, домены получаются не те

`ensureNode` жёстко создаёт:

```text
name: "localhost"
host: "localhost"
```

`ensureClusterDomains` строит домен ноды как `<node.name>.<root>`, то есть:

```text
localhost.<base>
api.localhost.<base>
gui.localhost.<base>
```

Целевая схема — `<node>.<base>`, `api.<node>.<base>`, `gui.<node>.<base>`.

Дополнительно:

- GUI-приложение создаётся с доменом `gui.<base>`;
- системный GUI-домен в `cluster_settings` — `gui.localhost.<base>`;
- получаются два разных GUI-домена.

Нужно:

- флаги `--node-name` / `--node-domain` или автоопределение от hostname;
- обновление `localAddress` у существующей ноды;
- единый источник GUI-домена из `cluster_settings`.

#### 3.5.1. Установщик ждёт устаревший артефакт `docker-compose.yml`

`nodeStages()` (`internal/steps/bootstrap.go`) и `--doctor`
(`internal/steps/doctor.go`) до сих пор считают признаком успешного
`INSTALL REGISTRY` файл `/data/registry/docker-compose.yml`. В текущей
версии core `installRegistryToNode` вызывает `SystemAppService.syncRegistry`:
registry создаётся как системный контейнер `docker-registry`
(`network_mode: host`, `127.0.0.1:5000`, фиксированные имена/тома/лейблы)
через `ansible/registry.yml`, без `docker-compose`.

На чистой установке это даёт ложный провал стадии после успешного ansible,
а `--doctor` показывает сломанный registry/nginx по несуществующим файлам.

Нужно:

- заменить проверку артефакта `INSTALL REGISTRY` на факт наличия
  контейнера `docker-registry` с меткой `megapolos.system.key=registry`
  и успешный `systemApp(key:"registry")`/health;
- для `INIT`/`PREPARE FOR CORE` проверять системные контейнеры по меткам
  (`megapolos.system.key=ingress`, `megapolos_id`), а не только имя/файл
  `core.conf`;
- убрать ожидание `docker-compose.yml` из `--doctor` и `--wipe`.

#### 3.5.2. Системные приложения не учитываются в `wipe` и диагностике

Системные контейнеры теперь имеют имена `nginx` и `docker-registry` (а не
`megapolos-*`) и метки `megapolos.system=true`/`megapolos_id`. Текущий
`--wipe` удаляет контейнеры фильтром `name=megapolos`, поэтому не удаляет
`nginx`/`docker-registry`, оставляя осиротевшие системные контейнеры и
данные в `/data/nginx` и `/data/registry`.

Нужно:

- в `wipe` удалять контейнеры по метке `megapolos.system=true` (или
  `label=megapolos_id`) и явно описать, что происходит с томами
  `/data/nginx` и `/data/registry` при `--wipe`/`--reset-db`;
- в `--doctor` проверять `systemApps`/`webServers`: health `registry` и
  `ingress`, соответствие `web_server.node_id`, наличие `container` у
  `DockerRegistry`, метки `megapolos_id`/`megapolos.system` на контейнерах;
- не требовать ручного создания цепочки `App → Configuration → AppVersion →
  AppInstance → Container` для `registry`/`ingress` — её ведёт ядро
  (`SystemAppService`, владелец `megapolos-system`).

#### 3.5.3. `installApp(system: true)` больше не означает «системное приложение»

В новой модели `AppRepo.installApp()` игнорирует входной флаг `system`:
`system=true` и `system_unique_key` выставляются только
`SystemAppService` для `registry`/`ingress`. Установщик всё ещё передаёт
`"system": true` для DBMS и `megapolos-gui` (`dbmsChain`, `deployGUIApp`),
но это больше не даёт `system: true` в БД (и не должно).

Нужно:

- убрать зависимость от `system: true` в `installApp` для DBMS/GUI;
- для DBMS использовать `infrastructureType: DatabaseSystem` (без
  `system_unique_key`);
- для GUI оставить обычное приложение `infrastructureType: Application`;
- не пытаться создавать/менять `systemUniqueKey` через GraphQL input —
  он не экспонируется.

#### 3.5.4. Пароль registry и порядок рендера `config.json`

Теперь `SystemAppService.ensureRegistryProfile()` синхронизирует
`DockerRegistry.user/password` из `config.json` (потому что htpasswd
registry генерируется из `config.registryUser/Password`). Текущий
установщик читает существующий пароль registry только в `ensureRegistry`
(внутри bootstrap), уже после шага `config:core`/`RenderCoreConfig`. При
повторной установке с другим сгенерированным паролем `config.json` и
существующий htpasswd расходятся, а reconcile ядра перезапишет профиль в
БД неверным паролем.

Нужно:

- читать пароль существующего `DockerRegistry` до рендера `config.json`
  (или брать из `installer.cfg`/секретов и гарантировать совпадение с
  htpasswd);
- в `RenderCoreConfig` добавить `registryContainer` (по умолчанию
  `docker-registry`) для системного registry/GC;
- после bootstrap проверять, что `docker_registry.container` указывает на
  системный контейнер, а `user/password` совпадают с `config.json`.

#### 3.5.5. В оффлайн-набор не входит `httpd:2` для htpasswd registry

`ansible/registry.yml` при каждом sync/reconcile выполняет
`docker run --entrypoint htpasswd httpd:2 ...` для генерации
`/data/registry/auth/htpasswd`. В `dockerImages` установщика сейчас только
`registry:2`, `nginx:latest`, `node:18`, `busybox:1.35`; в оффлайн-бандле
`httpd:2` отсутствует, поэтому `INSTALL REGISTRY` на изолированной ноде
упадёт на pull.

Нужно добавить `httpd:2` в `dockerImages`, `vm/make-bundle*.sh`, кэш образов
и проверку `--doctor`.

## P1 — противоречат текущей модели

#### 3.6. GUI-сертификат подписывается локально ключом CA

Файл: `internal/steps/all.go`.

Шаг читает `caDir/ca.key` и через `openssl` выпускает сертификат на
`gui.<base>`.

Текущая архитектура: все внутренние сертификаты выпускает ядро, приватный
ключ CA на ноды не передаётся.

Нужно:

- убрать локальную подпись;
- использовать сертификат, выпущенный ядром, и домен из `cluster_settings`.

#### 3.7. Публикация порта GUI и legacy API `:5104`

`deployGUIApp` создаёт контейнер с:

```text
outerPort: 3000
```

и fallback API:

```text
https://<base>:5104
```

Текущая модель:

- nginx проксирует напрямую на `container_ip:inner_port`;
- для доменных портов публикация не нужна;
- API живёт на `https://api.<node-domain>` через nginx :443.

Нужно:

- убрать `outerPort` для GUI-приложения (или сделать явной опцией);
- убрать fallback `:5104`, использовать домен из `cluster_settings`;
- обеспечить fail, если домен/сертификат не подготовлены.

#### 3.8. Нет overlay/VPN и сетевой изоляции

Установщик умеет только:

```text
--network-mode
--network-pool
--node-subnet-prefix
```

Нет:

- `vpnPool`, `vpnSubnetPrefix`, `vpnUseVti`;
- VXLAN/WireGuard;
- `br_netfilter` и `bridge-nf-call-iptables=1`;
- `raw PREROUTING` ACCEPT;
- peer-deny и no-NAT;
- маршрутов между подсетями нод.

После установки вторая нода, добавленная через UI, не получит межнодового
контейнерного взаимодействия.

Нужно либо реализовать транспортный слой, либо явно документировать, что
установщик ставит только первую ноду без межнодовой сети.

#### 3.9. Base-domain создаётся с неправильной областью

`ensureBaseDomain` создаёт домен сразу как:

```text
scope: global
kind: root
isPublic: true
```

Даже если `base-domain` локальный.

Core в `ensureClusterDomains` считает `baseDomain == localRoot` локальным
случаем и глобальный корень не создаёт. Установщик создаёт его заранее —
возможны дубли и неверная плоскость.

Нужно либо не создавать базовый домен вручную, либо передавать scope/isPublic
по фактическому домену.

#### 3.10. DB-роль SUPERUSER

`dbStep` создаёт роль:

```text
CREATE ROLE ... SUPERUSER LOGIN
```

Для текущей модели это избыточные права. Нужно:

- минимально необходимые привилегии;
- отдельная роль для приложений;
- отдельный пользователь для миграций.

#### 3.11. Static GUI — legacy-режим

Static GUI поднимает nginx на 8080/4443 и обслуживает собранный фронт.

Проблемы:

- дублирует nginx;
- обходит доменную модель и сертификаты ядра;
- создаёт второй TLS-стек.

Нужно либо явно пометить legacy, либо убрать из дефолтов TUI.

#### 3.12. В `config.json` не хватает новых полей

`RenderCoreConfig` не пишет:

- `networkReservedSubnets`;
- `vpnPool`, `vpnSubnetPrefix`, `vpnUseVti`;
- `leaveSwarm`;
- `leEmail`, `leStaging`, `acmeWebroot`, `caDir`;
- `registryContainer` (имя системного контейнера registry, для GC/статистики);
- `nodeMetrics`.

Часть имеет дефолты в коде, но управлять ими из установщика нельзя.

### P2 — сопровождение и проверки

#### 3.13. `mikro-orm schema:update --run` перед миграциями

Сначала выполняется `schema:update`, потом реестр миграций. Это:

- маскирует отсутствующие миграции;
- может удалять/менять колонки и типы;
- делает схему зависимой от текущих entity, а не от версионированных миграций.

Лучше опираться на миграции, а `schema:update` использовать только
контролируемо.

#### 3.14. Нет проверки совместимости с core

`core-ref` и `gui-ref` по умолчанию `main`. Нет:

- минимальной поддерживаемой версии core;
- проверки наличия нужных GraphQL-мутаций/запросов (включая `systemApps`,
  `webServers`, `reconcileSystemApp`);
- проверки соответствия набора миграций (`045–048` в текущем core).

Можно поставить несовместимую версию и получить ошибку в середине установки.

#### 3.15. Doctor проверяет не всё

`--doctor` смотрит nginx, порты, токен, артефакты, но не проверяет:

- `dbms.host` и доступность БД с ноды;
- `pg_hba` для адресов нод;
- домены в `cluster_settings`;
- маршруты/overlay;
- фактическую связность контейнеров;
- `systemApps`/`webServers` (health registry/ingress, связи `container`/
  `node`/`web_server`);
- наличие Docker-образов для system-app (`registry:2`, `nginx:latest`,
  `httpd:2`).

#### 3.16. Документация отстаёт от кода

README всё ещё содержит:

- упоминания `devMode`;
- GUI на `:4443`, API на `:5104`;
- static GUI как основной режим;
- ручное создание nginx/registry (теперь это системные приложения ядра).

Часть уже исправлена в коде, но не в тексте.

---

## 4. Рекомендуемый порядок исправлений

1. Убрать `Requires=postgresql.service`.
2. Добавить 045–048 и CI-проверку синхронизации миграций.
3. Убрать гонку `Dbms`: создавать до init, всегда завершать `updateNode`,
   `dbms.host` = `localAddress`.
4. Поставить Docker CE нужной версии с hold и проверкой версии.
5. Добавить `--node-name`/`--node-domain`, убрать жёсткий `localhost`.
6. Перевести стадии/doctor/wipe на системные приложения (убрать ожидание
   `docker-compose.yml`, проверять `systemApps`/`webServers` и метки
   `megapolos.system`/`megapolos_id`).
7. Убрать `system: true` из `installApp` для DBMS/GUI и синхронизировать
   учётку registry до рендера `config.json` (добавить `registryContainer`).
8. Убрать локальную подпись GUI-сертификата ключом CA.
9. Убрать `outerPort: 3000` и fallback API `:5104`.
10. Добавить настройки overlay/VPN и `br_netfilter` либо явно
    документировать отсутствие межнодового слоя.
11. Сузить права DB-роли.
12. Обновить doctor и README.

---

## 5. Критерии готовности

- `updateNode` не останавливает ядро при рестарте PostgreSQL.
- На чистой БД применяются все миграции core, включая 045–048.
- После установки `dbms.host` указывает на адрес ноды, а не `localhost`.
- С второй ноды проходит подключение к БД без ручного `updateNode`.
- Docker CE зафиксирован и удерживается (`apt-mark hold`).
- Домены ноды и системные домены соответствуют `<node>.<base>`.
- GUI работает через домен и сертификат ядра, без публикации `outerPort`.
- Системные приложения `registry` и `ingress` созданы ядром, имеют
  `system=true`/`system_unique_key`, контейнеры `docker-registry`/`nginx`
  с метками `megapolos_id`/`megapolos.system`, health `healthy`;
- `--doctor` обнаруживает расхождения БД, доменов, системных приложений и
  сети.
- `go test ./...` и `go vet ./...` проходят.

---

## 6. Сверка с `install/install-ubuntu24-deps.sh` из ветки `old_fixes`

Bash-скрипт из `old_fixes` — установщик внешних зависимостей для Ubuntu
24.04 с PostgreSQL в Docker и запуском core через pm2. Целиком переносить
его в Go-инсталлятор не нужно: Go-установщик уже делает больше (идемпотентные
стадии, миграции, GraphQL-bootstrap, systemd, оффлайн-бандл, host PostgreSQL).

Что имеет смысл перенести:

- **Docker CE фиксированной версии** (`28.5.2`, `containerd`, `docker-ce-cli`),
  `apt-mark hold`, отказ от downgrade/upgrade при несовпадении версии и
  проверка минимальной версии — сейчас Go ставит `docker.io` (см. 3.4);
- **Конфликт compose-пакетов**: удалять `docker-compose-plugin`, если
  используется `docker-compose-v2`, и не тянуть оба одновременно; в native
  compose вообще не обязателен, нужен только для swarm-режима;
- **`registryContainer: "docker-registry"` и `registryHost/User/Password` в
  `config.json`** — перенести в `RenderCoreConfig` (см. 3.5.4 и 3.12);
- **Сохранение сгенерированных секретов** — в Go уже есть
  `/var/lib/megapolos/installer.cfg`; полезно добавить отдельные файлы
  `/root/megapolos-*.txt` по аналогии (частично уже есть) и не перетирать
  пароль существующего registry;
- **Проверка базовых утилит и версий в конце установки** (`docker/node/npm/
  psql/certbot/ansible`) — расширить итоговую сводку/`--doctor` системными
  приложениями.

Что переносить не нужно:

- **PostgreSQL в Docker** (`megapolos-postgres`, `/data/postgres`) — Go и
  system app DBMS работают с host PostgreSQL 16 (PGDG) и `dbms.host` ноды;
  смена модели сломает bootstrap и systemd-юнит;
- **pm2 и `ts-node index.ts`** — Go использует systemd (`npm run prod`);
  pm2 не нужен и конфликтует с управлением юнитом;
- **глобальные `nodemon/ts-node/typescript`** — core берёт ts-node из
  локальных `node_modules`;
- **`devMode` и старый `config.json`** — заменены на
  `useInternalCertificates`, `networkMode`, `networkPool` и др.; устаревшие
  поля не возвращать;
- **Установка из `old_fixes`/схема без миграций** — Go должен клонировать
  актуальную ветку и применять реестр миграций;
- **Ручное создание/запуск `nginx` и registry** — теперь это системные
  приложения ядра (`SystemAppService`), установщик только подготавливает
  `DockerRegistry`-профиль и запускает стадии/проверяет health.

---

## 7. Статус реализации (выполнено)

- systemd-юнит: убран `Requires=postgresql.service`, добавлены `After=...`
  и `Wants=postgresql.service`.
- Реестр миграций расширен `045–048` с сентинелами и проверками объектов;
  неизвестные миграции core останавливают установку; добавлены тест
  синхронизации реестра и `.gitlab-ci.yml`.
- Bootstrap: `Dbms` создаётся/обновляется до `initNode` с `host=localAddress`;
  финальный `updateNode(init:false)` выполняется всегда.
- Docker CE ставится из официального репозитория с фиксацией версии
  (`28.5.2` / containerd `2.4.2`), проверкой версии и `apt-mark hold`.
- Добавлены `--node-name`/`--node-domain`, имя ноды по умолчанию из hostname,
  обновление `localAddress`; домены — через `ensureClusterDomains`/`setNodeDomain`.
- Стадии, `--doctor` и `--wipe` переведены на системные приложения и метки
  `megapolos.system`/`megapolos_id`; ожидание `docker-compose.yml` убрано.
- `installApp` для DBMS/GUI больше не передаёт `system: true`; пароль registry
  читается из БД до рендера `config.json`; добавлен `registryContainer`;
  после bootstrap проверяются health системных приложений и согласованность
  `DockerRegistry` с `config.json`.
- `httpd:2` добавлен в `dockerImages` и `vm/make-bundle.sh`.
- GUI-приложение: убраны `outerPort: 3000` и fallback `:5104`; API/GUI-домены
  берутся из `cluster_settings`; static GUI помечен legacy, локальная подпись
  сертификата ключом CA убрана (используется сертификат ноды от ядра).
- `RenderCoreConfig` расширен полями сети/VPN/ACME/CA/nodeMetrics/leaveSwarm;
  добавлены соответствующие флаги и сохранение в `installer.cfg`.
- DB-роль создаётся/переводится в `LOGIN CREATEDB CREATEROLE NOSUPERUSER`;
  безусловный `schema:update` убран (только `--schema-update`).
- Добавлена проверка совместимости core по GraphQL (`core:compat`); `--doctor`
  проверяет systemApps/webServers, метки, `dbms.host`, `pg_hba`, домены,
  overlay, образы и версии утилит. README и TUI обновлены.

---

## 8. Автонастройка локальной сети нод (реализовано)

> Реализовано в установщике (`network:local`, netplan) и в ядре
> (`Node.networkLocalInterface/networkLocalCidr/manageLocalNetwork`,
> `ansible/network_local.yml`, миграция `049`).

### 8.1. Назначение

Речь о сети между нодами кластера (например, приватный интерфейс `ens6`
`10.1.116.0/24` с адресами `10.1.116.130` и `10.1.116.129`), а не о
публичной сети (`ens3`) и не о контейнерной сети/overlay ядра.

Нужно, чтобы при установке было достаточно знать локальный IP (и при
необходимости интерфейс/префикс), а установщик и/или ядро сами создавали
netplan-конфиг и использовали этот адрес как `node.localAddress`.

### 8.2. Поля ноды и флаги установщика

Поля Node/GraphQL (добавить миграцией, например `049-node-local-network.sql`):

- `networkLocalInterface` — имя интерфейса (например `ens6`); пусто = auto;
- `networkLocalCidr` — CIDR локального адреса (например `10.1.116.130/24`);
- `manageLocalNetwork` — явный флаг «разрешить Megapolos управлять локальной
  сетью на ноде», по умолчанию `false`; для self-ноды установщик ставит `true`,
  если задан локальный адрес.

Поля входят в `NodeInput`/`NodeUpdateInput` и отображаются в GUI. Для первой
(core) ноды установщик передаёт их при `createNode`/`editNode`.

Флаги/параметры установщика (и env `MEGAPOLOS_*`, поля TUI, `installer.cfg`):

- `--network-local-cidr=<ip[/prefix]>` — локальный адрес ноды; если маска не
  указана, **по умолчанию предполагается `/24`** (`10.1.116.130` →
  `10.1.116.130/24`);
- `--network-local-interface=<iface|auto>` — интерфейс; по умолчанию `auto`;
- `--manage-local-network=true|false` — управлять ли netplan-файлом; по
  умолчанию `true`, если задан `--network-local-cidr`, иначе `false`.

В `Opts` установщика:

- `NetworkLocalCidr` (нормализованный CIDR);
- `NetworkLocalInterface` (выбранный/заданный интерфейс);
- `ManageLocalNetwork`;
- `LocalAddress` = IP-часть CIDR (используется как `node.localAddress`,
  `dbms.host`, для `pg_hba`, ingress, doctor).

### 8.3. Выбор интерфейса и префикса

Если `manageLocalNetwork` включён и задан `networkLocalCidr`:

1. Если `networkLocalInterface` указан явно — проверить, что интерфейс
   существует и является физическим ethernet.
2. Иначе проверить `ip -o -4 addr show`: если этот IP уже настроен на каком-то
   интерфейсе — использовать его и ничего не менять.
3. Иначе исключить:
   - интерфейс default-маршрута;
   - `lo`, `docker*`, `br-*`, `veth*`, `vxlan*`, `tun*`, `wg*`;
   - интерфейсы с другим глобальным IPv4.
4. Если остался ровно один кандидат — выбрать его.
5. Если кандидатов 0 или больше одного — остановиться с понятной ошибкой и
   попросить явно указать `networkLocalInterface` / `--network-local-interface`.

Префикс:

- из `--network-local-cidr`, если он указан (`/24`);
- иначе `/24` по умолчанию с предупреждением в лог;
- при наличии IP нескольких нод можно вычислить общий префикс, но `/24` остаётся
  дефолтом.

Проверки:

- IPv4, не loopback/multicast;
- CIDR не пересекается с `networkPool`, `networkReservedSubnets` и Docker-
  подсетями;
- адрес не занят другим интерфейсом.

### 8.4. Работа установщика

Новый шаг DAG `network:local` (до `bootstrap`, после базовых пакетов):

1. Если `ManageLocalNetwork == false` или `NetworkLocalCidr == ""` — шаг
   пропускается (поведение как раньше).
2. Если IP уже настроен на выбранном интерфейсе:
   - если существующий `/etc/netplan/60-megapolos-lan.yaml` наш (с маркером) —
     обновить при необходимости;
   - если файл ручной/чужой — не перезаписывать, продолжить с предупреждением.
3. Если IP не настроен:
   - если `/etc/netplan/60-megapolos-lan.yaml` существует без маркера
     `# Managed by Megapolos` — не трогать и завершить шаг ошибкой;
   - сделать backup существующего файла;
   - записать `/etc/netplan/60-megapolos-lan.yaml` (0600, root):

     ```yaml
     # Managed by Megapolos installer
     network:
       version: 2
       ethernets:
         ens6:
           addresses:
             - 10.1.116.130/24
           optional: true
     ```

   - выполнить `netplan generate`, затем `netplan apply`;
   - проверить, что `ip -4 addr show dev <iface>` содержит нужный CIDR;
   - при ошибке восстановить backup.
4. Публичный интерфейс, default-маршрут, DNS и `50-cloud-init.yaml` не
   изменяются; gateway для локальной сети не задаётся.

`--wipe`:

- удалять `/etc/netplan/60-megapolos-lan.yaml` только если в файле есть маркер
  `# Managed by Megapolos installer` (или `# Managed by Megapolos` от ядра);
- ручной файл без маркера не удалять;
- после удаления выполнить `netplan generate`/`netplan apply`, только если файл
  был наш.

`--doctor`:

- проверять наличие IP/CIDR на интерфейсе и совпадение с `node.localAddress`;
- проверять маркер netplan-файла и предупреждать, если файл ручной;
- проверять отсутствие конфликтов с `networkPool`/Docker-сетями.

### 8.5. Работа ядра Megapolos

Для первой (core) ноды сеть настраивает установщик; ядро только использует
`node.localAddress`/новые поля в существующих playbook’ах (`init.yml`,
`core.yml`, `deploy_native.yml`, reconcile СУБД, сертификаты, firewall/overlay).

Для нод, добавляемых через GUI/API:

1. Пользователь задаёт в форме ноды:
   - `localAddress` (IP без маски или CIDR);
   - `networkLocalInterface` (пусто = auto);
   - `networkLocalCidr` (если пусто — из `localAddress` с маской `/24`);
   - `manageLocalNetwork = true` (явное согласие на управление сетью).
2. В `initNode`/`updateNode` перед основными playbook’ами запускается
   `ansible/network_local.yml` (условно), только если `manageLocalNetwork`:
   - определяет интерфейс/IP по тем же правилам, что и установщик;
   - если IP уже есть — no-op;
   - если файл с маркером Megapolos — backup + обновление;
   - если файл ручной без маркера — ошибка без перезаписи;
   - генерирует тот же netplan-шаблон и применяет его (`netplan generate`,
     `netplan apply`, проверка IP).
3. После настройки используются существующие механизмы ядра:
   - `localAddress` для SSH/Docker API/сертификатов (SAN);
   - `localAddress` как underlay overlay/VXLAN;
   - адрес в `network_peers`, firewall/allowlist;
   - адрес в `pg_hba` на core-ноде;
   - `dbms.host` = `localAddress` ноды-владельца.
4. `networkLocalCidr`/`networkLocalInterface`/`manageLocalNetwork` сохраняются
   в БД и доступны в GraphQL/GUI и `--doctor` ядра.
5. При изменении полей в GUI и `updateNode` playbook идемпотентно применяет
   новый CIDR/интерфейс; при выключенном `manageLocalNetwork` ядро сеть не
   трогает.

### 8.6. Ограничения

- при нескольких свободных ethernet-интерфейсах автоопределение невозможно —
  требуется явный `networkLocalInterface`;
- один IP без маски трактуется как `/24` (с явным предупреждением);
- netplan-конфиг поддерживается для Ubuntu/Debian; на системах без netplan
  шаг завершается понятной ошибкой;
- gateway/DNS/публичныйdefault-маршрут не меняются — локальная сеть работает
  как connected-маршрут;
- ручные netplan-файлы без маркера Megapolos автоматически не перезаписываются.
