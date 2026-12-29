package steps

import (
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"megapolos/installer/internal/sys"
)

// =============================================================================
// Схема БД: реестр миграций install/0NN-*.sql
//
// Проблема, которую закрывает файл:
//   - newpostgresql.sql (снапшот) заливается ТОЛЬКО в пустую БД, поэтому
//     исправления дампа не попадают на существующую установку;
//   - src/migrations каталога нет, таблицы трекинга нет, install/0NN-*.sql
//     не выполняет ни ядро, ни установщик (их применяли руками);
//   - единственный «догон» схемы — mikro-orm schema:update, который не создаёт
//     M2M-pivot, а его ошибка глушилась как WARN.
// Итог на стенде: новое ядро + старая схема → createAppVersion падал с
// «отношение app_module_version не существует».
//
// Решение: миграции применяются установщиком по порядку, с таблицей учёта
// megapolos_schema_migration и сентинелами. Сентинел — SQL-проверка «объект
// уже есть»; если да, файл не выполняется (в 026/027/029/030/031 нет
// IF NOT EXISTS, прямой прогон упал бы на already exists).
// =============================================================================

const migrationsTable = "megapolos_schema_migration"

// migration — одна инкрементальная миграция снапшота.
type migration struct {
	// Name — имя файла в megapolos-core/install.
	Name string
	// Sentinel — SQL, возвращающий строку, если объект миграции уже существует.
	// Пусто — миграция всегда выполняется (данные/идемпотентный скрипт).
	Sentinel string
	// Expect — что должно существовать после применения (имя таблицы).
	// Используется финальной проверкой схемы (assertSchemaSentinels).
	ExpectTable string
	// ExpectColumn — опционально: table.column, которое должно существовать.
	ExpectColumn string
	// ExpectTables/ExpectColumns — дополнительные объекты миграции.
	ExpectTables  []string
	ExpectColumns []string
}

// migrations — реестр в порядке применения. Список начинается с 026:
// объекты 001..025 содержатся в newpostgresql.sql и в любом живом стенде.
var migrations = []migration{
	{
		Name:         "026-add-infrastructure-type-to-app.sql",
		Sentinel:     colSentinel("app", "infrastructure_type"),
		ExpectColumn: "app.infrastructure_type",
	},
	{
		Name:         "027-add-system-flag-to-app.sql",
		Sentinel:     colSentinel("app", "system"),
		ExpectColumn: "app.system",
	},
	{
		Name:     "028-add-preset-tech-stacks.sql",
		Sentinel: "SELECT 1 FROM tech_stack WHERE name = 'HTML/CSS/JS' LIMIT 1",
	},
	{
		Name:         "029-add-is_private-to-repository.sql",
		Sentinel:     colSentinel("repository", "is_private"),
		ExpectColumn: "repository.is_private",
	},
	{
		Name:         "030-add-is_zero-to-app_version.sql",
		Sentinel:     colSentinel("app_version", "is_zero"),
		ExpectColumn: "app_version.is_zero",
	},
	{
		Name: "031-add-app-module-version.sql",
		// Миграция не идемпотентна (CREATE TABLE без IF NOT EXISTS) —
		// проверяем таблицу, колонку и оба pivot-а.
		Sentinel:     "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='app_module_version' LIMIT 1",
		ExpectTable:  "app_module_version",
		ExpectColumn: "app_version.hash",
	},
	{
		Name:         "032-add-is-default-to-configuration.sql",
		Sentinel:     colSentinel("configuration", "is_default"),
		ExpectColumn: "configuration.is_default",
	},
	{
		Name: "033-add-internal-network-connection.sql",
		// Таблица создаётся IF NOT EXISTS, но ADD CONSTRAINT — без проверки.
		Sentinel:    "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='internal_network_connection' LIMIT 1",
		ExpectTable: "internal_network_connection",
	},
	{
		Name:         "033-add-root-domain-to-configuration.sql",
		Sentinel:     colSentinel("configuration", "root_domain_id"),
		ExpectColumn: "configuration.root_domain_id",
	},
	{
		Name:        "034-add-node-metric.sql",
		Sentinel:    "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='node_metric' LIMIT 1",
		ExpectTable: "node_metric",
	},
	{
		Name: "034-dedupe-internal-network-connection.sql",
		// Идемпотентна (DELETE + CREATE UNIQUE INDEX IF NOT EXISTS), но
		// осмысленна только вместе с 033 — сентинела нет.
		ExpectTable: "internal_network_connection",
	},
	{
		Name:         "035-node-topology.sql",
		Sentinel:     colSentinel("node", "public_address"),
		ExpectColumn: "node.public_address",
	},
	{
		Name:        "036-certificate.sql",
		Sentinel:    "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='certificate' LIMIT 1",
		ExpectTable: "certificate",
	},
	{
		// Каталоги приложений: несколько источников вместо одного config.catalogUrl.
		Name:        "037-add-catalog.sql",
		Sentinel:    "SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='catalog' LIMIT 1",
		ExpectTable: "catalog",
	},
	{
		// Тип источника каталога: remote | local. Без этой колонки ядро не
		// поднимает Local App Store (seedCatalogs ищет kind='local'), поэтому
		// шаг db-migrate обязан её создать и проверить в финальной сверке.
		Name:         "038-add-catalog-kind.sql",
		Sentinel:     colSentinel("catalog", "kind"),
		ExpectColumn: "catalog.kind",
	},
	{
		// Иерархия доменов и наследуемая публичность. Миграция идемпотентна.
		Name:         "039-add-hierarchy-and-is_public.sql",
		Sentinel:     colSentinel("domain", "parent_id"),
		ExpectColumn: "domain.parent_id",
	},
	{
		// Backfill parent_id для существующих доменов. Скрипт идемпотентен
		// (UPDATE только строк с parent_id IS NULL), сентинела нет.
		Name: "040-backfill-domain-parent_id.sql",
	},
	{
		// Несколько портов у контейнера. Таблица может быть создана раньше
		// через mikro-orm schema:update, поэтому сентинела нет: миграция
		// обязана выполнить идемпотентный backfill старых outer_port/domain.
		Name:        "041-add-container-port.sql",
		ExpectTable: "container_port",
	},
	{
		// Зоны (Zone/Hosting), локальные/глобальные адреса и домены нод,
		// два корневых домена, видимость registry, поля Certificate.
		Name:         "042-add-zones-and-local-global-networks.sql",
		Sentinel:     colSentinel("zone", "supports_local_network"),
		ExpectTable:  "zone",
		ExpectColumn: "node.local_address",
	},
	{
		// Backfill зон, корней, legacy host -> address/domain, конфигураций
		// и registry. Идемпотентна (INSERT/UPDATE ... WHERE NOT EXISTS/NULL).
		Name: "043-backfill-zones.sql",
	},
	{
		// Системные домены как сущности: api/gui в cluster_settings,
		// local/global domain у registry. Ссылки на domain.
		Name:         "044-add-service-domain-links.sql",
		Sentinel:     colSentinel("cluster_settings", "local_api_domain_id"),
		ExpectColumn: "cluster_settings.local_api_domain_id",
	},
	{
		Name:         "045-add-dbms-config-hash.sql",
		Sentinel:     colSentinel("dbms", "config_hash"),
		ExpectColumn: "dbms.config_hash",
	},
	{
		// Системные приложения registry/ingress: system_unique_key, поля
		// контейнера, web_server.node_id, health/specHash профилей.
		Name:         "046-system-applications.sql",
		Sentinel:     colSentinels([]string{"app.system_unique_key", "container.docker_name", "web_server.node_id"}),
		ExpectTable:  "web_server",
		ExpectColumn: "app.system_unique_key",
		ExpectTables: []string{"web_server"},
		ExpectColumns: []string{
			"container.docker_name", "container.labels", "container.spec_hash",
			"container_volume.is_read_only", "web_server.node_id",
			"docker_registry.config_hash", "docker_registry.health_status",
		},
	},
	{
		// Межнодовый overlay, VTEP-поля нод, связь на container_port.
		Name:          "047-inter-node-overlay.sql",
		Sentinel:      colSentinels([]string{"network_overlay.type", "node.overlay_address", "internal_network_connection.to_container_port_id"}),
		ExpectTable:   "network_overlay",
		ExpectColumn:  "node.overlay_address",
		ExpectColumns: []string{"internal_network_connection.to_container_port_id"},
	},
	{
		// У доменных портов/контейнеров не должно быть outer_port. Идемпотентна.
		Name:     "048-zero-domain-outer-ports.sql",
		Sentinel: "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM container_port WHERE domain_id IS NOT NULL AND outer_port IS NOT NULL) AND NOT EXISTS (SELECT 1 FROM container WHERE domain_id IS NOT NULL AND outer_port IS NOT NULL)",
	},
	{
		// Локальная сеть ноды: интерфейс, CIDR и разрешение управления netplan.
		Name:          "049-node-local-network.sql",
		Sentinel:      colSentinels([]string{"node.network_local_cidr", "node.network_local_interface", "node.manage_local_network"}),
		ExpectColumn:  "node.network_local_cidr",
		ExpectColumns: []string{"node.network_local_interface", "node.manage_local_network"},
	},
	{
		// GitLab-подобный workflow MR: поля MR, комментарии, approvals, активность.
		Name: "050-merge-request-workflow.sql",
		Sentinel: colSentinels([]string{
			"multi_merge_request.number", "multi_merge_request.draft",
			"multi_merge_request.conflict_resolutions", "multi_merge_request.merged_at",
		}),
		ExpectTable:  "merge_request_comment",
		ExpectTables: []string{"merge_request_approval", "merge_request_activity"},
		ExpectColumn: "multi_merge_request.number",
		ExpectColumns: []string{
			"multi_merge_request.author_name", "multi_merge_request.draft",
			"multi_merge_request.labels", "multi_merge_request.assignees",
			"multi_merge_request.reviewers", "multi_merge_request.merge_strategy",
			"multi_merge_request.merge_commit_message", "multi_merge_request.merged_at",
			"multi_merge_request.merged_by", "multi_merge_request.closed_at",
			"multi_merge_request.conflict_resolutions",
			"multi_merge_request.source_version_id", "multi_merge_request.target_version_id",
		},
	},
	{
		// Оставшиеся возможности MR: checks, метки, пользователи, уведомления,
		// метаданные версии, обязательные approvals.
		Name: "051-mr-remaining.sql",
		Sentinel: colSentinels([]string{
			"app_version.change_kind", "app_version.merge_request_id",
			"merge_request_comment.side", "notification.is_read",
		}),
		ExpectTable: "merge_request_check",
		ExpectTables: []string{
			"label", "multi_merge_request_label", "multi_merge_request_assignee",
			"multi_merge_request_reviewer", "notification",
		},
		ExpectColumn: "app_version.change_kind",
		ExpectColumns: []string{
			"app.required_approvals", "app_version.author_name",
			"app_version.merge_request_id", "merge_request_comment.side",
			"merge_request_comment.commit_id", "merge_request_comment.line_end",
		},
	},
	{
		// Backfill: первая версия издания всегда change_kind='initial'.
		Name:     "052-fix-initial-change-kind.sql",
		Sentinel: "SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM app_version WHERE is_zero = true AND change_kind IN ('manual', 'version'))",
	},
	{
		// app_instance.user_id становится nullable: инстансы больше не создают
		// отдельного пользователя.
		Name:     "053-app-instance-user-nullable.sql",
		Sentinel: "SELECT 1 FROM information_schema.columns WHERE table_name='app_instance' AND column_name='user_id' AND is_nullable='YES'",
	},
	{
		// Пользователи, пароли, сессии/refresh, PAT, одноразовые токены, аудит.
		Name: "054-users-auth.sql",
		Sentinel: colSentinels([]string{
			"user.email", "user.password_hash", "user.status", "user.token_version",
		}),
		ExpectTable: "user_session",
		ExpectTables: []string{
			"personal_access_token", "auth_one_time_token", "auth_audit_log",
		},
		ExpectColumn: "user.email",
		ExpectColumns: []string{
			"user.password_hash", "user.status", "user.must_change_password",
			"user.token_version", "user.is_system",
		},
	},
	{
		// Каталог групп/привилегий: is_root/is_system, granted_by_user_id,
		// уникальные индексы, служебные группы/пользователи.
		Name: "055-access-catalog.sql",
		Sentinel: colSentinels([]string{
			"group_user.is_root", "group_user.is_system",
			"group_user_privilege.granted_by_user_id",
		}),
		ExpectColumn: "group_user.is_root",
		ExpectColumns: []string{
			"group_user.is_system", "group_user_privilege.granted_by_user_id",
		},
	},
	{
		// Env-переменные с типом password у configuration/container.
		Name: "056-env-password-type.sql",
		Sentinel: "SELECT 1 WHERE EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='container_env_option' AND column_name='type') AND EXISTS (SELECT 1 FROM pg_constraint WHERE conname='configuration_env_option_type_check' AND pg_get_constraintdef(oid) LIKE '%password%')",
		ExpectColumn: "container_env_option.type",
	},
	{
		// Привязка уведомлений/MR/версий к пользователю (nullable FK) + backfill.
		Name: "057-email-notifications-mr-users.sql",
		Sentinel: colSentinels([]string{
			"multi_merge_request.author_user_id",
			"multi_merge_request.merged_by_user_id",
			"merge_request_comment.author_user_id",
			"notification.recipient_user_id",
		}),
		ExpectColumn: "multi_merge_request.author_user_id",
		ExpectColumns: []string{
			"multi_merge_request.merged_by_user_id",
			"merge_request_comment.author_user_id",
			"merge_request_activity.author_user_id",
			"merge_request_approval.reviewer_user_id",
			"app_version.author_user_id",
			"notification.recipient_user_id",
		},
	},
}

// colSentinels — SQL-проверка существования набора колонок table.column.
// Возвращает строку только если все колонки уже есть.
func colSentinels(cols []string) string {
	var parts []string
	for _, c := range cols {
		p := strings.SplitN(c, ".", 2)
		if len(p) != 2 {
			continue
		}
		parts = append(parts, fmt.Sprintf(
			"EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='%s' AND column_name='%s')",
			p[0], p[1]))
	}
	return "SELECT 1 WHERE " + strings.Join(parts, " AND ")
}

// colSentinel — SQL-проверка существования колонки.
func colSentinel(table, column string) string {
	return fmt.Sprintf(
		"SELECT 1 FROM information_schema.columns WHERE table_name='%s' AND column_name='%s' LIMIT 1",
		table, column)
}

// psqlQ — запуск SQL-запроса от postgres; возвращает stdout.
func psqlQ(c *Ctx, sql string) (string, error) {
	return out(c, fmt.Sprintf(
		"sudo -u postgres psql -d %s -X -A -t -c %s",
		c.O.DBName, shellQuote(sql)))
}

// psqlTrue — true, если запрос вернул непустой результат.
func psqlTrue(c *Ctx, sql string) bool {
	s, err := psqlQ(c, sql)
	return err == nil && strings.TrimSpace(s) != ""
}

// dbObjectsNeedOwnershipFix — в public есть таблицы/последовательности/представления,
// принадлежащие не роли ядра (обычно postgres: дамп и миграции выполняются от него).
// Без передачи владения ядро получает «нет доступа к таблице …» (42501).
func dbObjectsNeedOwnershipFix(c *Ctx) (bool, error) {
	s, err := psqlQ(c, fmt.Sprintf(
		"SELECT 1 FROM pg_class c "+
			"JOIN pg_namespace n ON n.oid=c.relnamespace "+
			"JOIN pg_roles r ON r.oid=c.relowner "+
			"WHERE n.nspname='public' AND r.rolname <> %s "+
			"AND c.relkind IN ('r','p','v','m','S','f') LIMIT 1",
		shellQuoteLiteral(c.O.DBUser)))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(s) != "", nil
}

// ensureDbObjectOwnership — передаёт владение объектами public роли ядра.
// REASSIGN OWNED BY postgres недоступен: он падает на системном расширении
// plpgsql, поэтому меняем владельца только пользовательских объектов public.
func ensureDbObjectOwnership(c *Ctx, w io.Writer) error {
	need, err := dbObjectsNeedOwnershipFix(c)
	if err != nil {
		return fmt.Errorf("проверка владельцев объектов БД: %w", err)
	}
	if !need {
		return nil
	}
	fmt.Fprintf(w, "объекты БД в public принадлежат не роли %s — передаю владение роли\n", c.O.DBUser)
	sql := fmt.Sprintf(`DO $do$
DECLARE
  r record;
  target text := %s;
BEGIN
  FOR r IN SELECT c.relname FROM pg_class c
           JOIN pg_namespace n ON n.oid=c.relnamespace
           JOIN pg_roles ro ON ro.oid=c.relowner
           WHERE n.nspname='public' AND ro.rolname <> target AND c.relkind IN ('r','p')
  LOOP
    EXECUTE format('ALTER TABLE public.%%I OWNER TO %%I', r.relname, target);
  END LOOP;
  FOR r IN SELECT c.relname FROM pg_class c
           JOIN pg_namespace n ON n.oid=c.relnamespace
           JOIN pg_roles ro ON ro.oid=c.relowner
           WHERE n.nspname='public' AND ro.rolname <> target AND c.relkind='v'
  LOOP
    EXECUTE format('ALTER VIEW public.%%I OWNER TO %%I', r.relname, target);
  END LOOP;
  FOR r IN SELECT c.relname FROM pg_class c
           JOIN pg_namespace n ON n.oid=c.relnamespace
           JOIN pg_roles ro ON ro.oid=c.relowner
           WHERE n.nspname='public' AND ro.rolname <> target AND c.relkind='m'
  LOOP
    EXECUTE format('ALTER MATERIALIZED VIEW public.%%I OWNER TO %%I', r.relname, target);
  END LOOP;
  FOR r IN SELECT c.relname FROM pg_class c
           JOIN pg_namespace n ON n.oid=c.relnamespace
           JOIN pg_roles ro ON ro.oid=c.relowner
           WHERE n.nspname='public' AND ro.rolname <> target AND c.relkind='S'
  LOOP
    EXECUTE format('ALTER SEQUENCE public.%%I OWNER TO %%I', r.relname, target);
  END LOOP;
  FOR r IN SELECT p.proname, pg_get_function_identity_arguments(p.oid) AS args FROM pg_proc p
           JOIN pg_namespace n ON n.oid=p.pronamespace
           JOIN pg_roles ro ON ro.oid=p.proowner
           WHERE n.nspname='public' AND ro.rolname <> target AND p.prokind='f'
  LOOP
    EXECUTE format('ALTER FUNCTION public.%%I(%%s) OWNER TO %%I', r.proname, r.args, target);
  END LOOP;
  EXECUTE format('ALTER SCHEMA public OWNER TO %%I', target);
  EXECUTE format('GRANT ALL ON SCHEMA public TO %%I', target);
END
$do$;`, shellQuoteLiteral(c.O.DBUser))
	if err := sh(c, w, fmt.Sprintf(
		"sudo -u postgres psql -v ON_ERROR_STOP=1 -q -d %s -c %s",
		c.O.DBName, shellQuote(sql))); err != nil {
		return fmt.Errorf("передача владения объектами БД роли %s: %w", c.O.DBUser, err)
	}
	return nil
}

// shellQuote — безопасное экранирование для одинарных кавычек bash.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ensureMigrationsTable — таблица учёта применённых миграций.
// source: 'dump' (снапшот содержал объекты), 'sql' (файл выполнен),
// 'sentinel' (объекты уже были, файл пропущен).
func ensureMigrationsTable(c *Ctx, w io.Writer) error {
	return sh(c, w, fmt.Sprintf(
		`sudo -u postgres psql -v ON_ERROR_STOP=1 -q -d %s -c `+
			`"CREATE TABLE IF NOT EXISTS %s (`+
			`name text PRIMARY KEY, `+
			`applied_at timestamp(6) NOT NULL DEFAULT now(), `+
			`source text NOT NULL)"`,
		c.O.DBName, migrationsTable))
}

// migrationApplied — запись о миграции уже есть в таблице учёта.
func migrationApplied(c *Ctx, name string) bool {
	return psqlTrue(c, fmt.Sprintf(
		"SELECT 1 FROM %s WHERE name = %s LIMIT 1",
		migrationsTable, shellQuoteLiteral(name)))
}

// markMigration — фиксирует миграцию как применённую (идемпотентно).
func markMigration(c *Ctx, w io.Writer, name, source string) error {
	return sh(c, w, fmt.Sprintf(
		`sudo -u postgres psql -v ON_ERROR_STOP=1 -q -d %s -c `+
			`"INSERT INTO %s (name, source) VALUES (%s, %s) `+
			`ON CONFLICT (name) DO NOTHING"`,
		c.O.DBName, migrationsTable,
		shellQuoteLiteral(name), shellQuoteLiteral(source)))
}

// shellQuoteLiteral — строковый литерал SQL в одинарных кавычках.
func shellQuoteLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// markAllMigrationsFromDump — после заливки снапшота: все миграции реестра
// считаются применёнными (дамп содержит их объекты). source='dump'.
func markAllMigrationsFromDump(c *Ctx, w io.Writer) error {
	if err := ensureMigrationsTable(c, w); err != nil {
		return err
	}
	for _, m := range migrations {
		if err := markMigration(c, w, m.Name, "dump"); err != nil {
			return err
		}
	}
	fmt.Fprintf(w, "снапшот: %d миграций помечены применёнными (source=dump)\n", len(migrations))
	return nil
}

// pendingMigrations — имена миграций реестра, которые ещё не отмечены в
// таблице учёта. Легковесная проверка для DetectF (без выполнения SQL).
// Если таблицы учёта нет, но БД непустая — все миграции считаются
// неприменёнными: db-migrate должен один раз пройтись и расставить отметки.
func pendingMigrations(c *Ctx) []string {
	have := map[string]bool{}
	if psqlTrue(c, fmt.Sprintf(
		"SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='%s' LIMIT 1",
		migrationsTable)) {
		s, err := psqlQ(c, fmt.Sprintf("SELECT name FROM %s", migrationsTable))
		if err == nil {
			for _, line := range strings.Split(s, "\n") {
				if name := strings.TrimSpace(line); name != "" {
					have[name] = true
				}
			}
		}
	}
	var pending []string
	for _, m := range migrations {
		if !have[m.Name] {
			pending = append(pending, m.Name)
		}
	}
	return pending
}

// migrationPath — путь к файлу миграции: сначала бандл, затем клон ядра.
func migrationPath(c *Ctx, coreDir, name string) string {
	if c.O.BundleDir != "" {
		p := filepath.Join(c.O.BundleDir, "pg", "migrations", name)
		if sys.FileExists(c, c.Ex, p) {
			return p
		}
	}
	return filepath.Join(coreDir, "install", name)
}

// migrationObjectsPresent — все ожидаемые объекты миграции физически есть.
// Для миграций без Expect* (данные) считается, что проверять нечего.
func migrationObjectsPresent(c *Ctx, m migration) bool {
	tables := append([]string{}, m.ExpectTables...)
	if m.ExpectTable != "" {
		tables = append(tables, m.ExpectTable)
	}
	for _, table := range tables {
		q := fmt.Sprintf(
			"SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='%s' LIMIT 1",
			table)
		if !psqlTrue(c, q) {
			return false
		}
	}
	cols := append([]string{}, m.ExpectColumns...)
	if m.ExpectColumn != "" {
		cols = append(cols, m.ExpectColumn)
	}
	for _, col := range cols {
		parts := strings.SplitN(col, ".", 2)
		q := fmt.Sprintf(
			"SELECT 1 FROM information_schema.columns WHERE table_name='%s' AND column_name='%s' LIMIT 1",
			parts[0], parts[1])
		if !psqlTrue(c, q) {
			return false
		}
	}
	return true
}

// verifyMigrationRegistry — набор install/0*.sql в клоне ядра (начиная с 026)
// должен совпадать с реестром установщика. Неизвестная миграция означает, что
// установщик старше клонированного core и схема останется неполной.
func verifyMigrationRegistry(c *Ctx, coreDir string) error {
	installDir := filepath.Join(coreDir, "install")
	if !sys.FileExists(c, c.Ex, installDir) {
		return nil
	}
	out, err := out(c, "ls -1 "+installDir+"/0*.sql 2>/dev/null || true")
	if err != nil {
		return nil
	}
	known := make(map[string]bool, len(migrations))
	for _, m := range migrations {
		known[m.Name] = true
	}
	seen := make(map[string]bool)
	var unknown []string
	for _, line := range strings.Split(out, "\n") {
		name := strings.TrimSpace(filepath.Base(strings.TrimSpace(line)))
		if name == "" || !strings.HasSuffix(name, ".sql") {
			continue
		}
		// 001..025 — часть снапшота newpostgresql.sql, в реестре их нет.
		if len(name) < 3 || name[:3] < "026" {
			continue
		}
		seen[name] = true
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("в core есть миграции, неизвестные установщику: %s\n"+
			"Обновите установщик (megapolos-installer) или укажите совместимый --core-ref",
			strings.Join(unknown, ", "))
	}
	for _, m := range migrations {
		if !seen[m.Name] {
			return fmt.Errorf("миграция реестра %s отсутствует в %s/install", m.Name, coreDir)
		}
	}
	return nil
}

// applyPendingMigrations — прогоняет миграции реестра по порядку.
//
// Правила для каждой миграции:
//  1. Отметки нет, но объекты на месте (старый стенд / ручное применение /
//     снапшот) → пометить source='sentinel', файл НЕ выполнять
//     (026/027/029/030/031 не идемпотентны и упали бы на already exists).
//  2. Отметка есть, а объекта физически нет (БД пересоздали/объект удалили) →
//     снять отметку и применить файл заново — самовосстановление.
//  3. Иначе — выполнить файл (source='sql').
func applyPendingMigrations(c *Ctx, w io.Writer, coreDir string) error {
	if err := ensureMigrationsTable(c, w); err != nil {
		return err
	}

	appliedSQL, skippedSentinel, upToDate, repaired := 0, 0, 0, 0

	for _, m := range migrations {
		applied := migrationApplied(c, m.Name)
		present := migrationObjectsPresent(c, m)

		if applied && present {
			upToDate++
			continue
		}
		if applied && !present {
			fmt.Fprintf(w, "  %s: отмечена применённой, но объектов нет — применяю заново\n", m.Name)
			if err := sh(c, w, fmt.Sprintf(
				`sudo -u postgres psql -v ON_ERROR_STOP=1 -q -d %s -c "DELETE FROM %s WHERE name = %s"`,
				c.O.DBName, migrationsTable, shellQuoteLiteral(m.Name))); err != nil {
				return err
			}
			repaired++
		}

		// Объекты миграции уже есть — файл может быть не идемпотентен.
		if !applied && m.Sentinel != "" && psqlTrue(c, m.Sentinel) {
			if err := markMigration(c, w, m.Name, "sentinel"); err != nil {
				return err
			}
			fmt.Fprintf(w, "  %s: объекты уже есть — помечено без выполнения\n", m.Name)
			skippedSentinel++
			continue
		}

		path := migrationPath(c, coreDir, m.Name)
		if !sys.FileExists(c, c.Ex, path) {
			return fmt.Errorf("миграция %s не найдена (ожидался %s)", m.Name, path)
		}
		fmt.Fprintf(w, "  применяю %s\n", m.Name)
		if err := sh(c, w, fmt.Sprintf(
			"sudo -u postgres psql -v ON_ERROR_STOP=1 -q -d %s -f %s",
			c.O.DBName, path)); err != nil {
			return fmt.Errorf("миграция %s: %w", m.Name, err)
		}
		if err := markMigration(c, w, m.Name, "sql"); err != nil {
			return err
		}
		appliedSQL++
	}

	fmt.Fprintf(w, "миграции: выполнено %d, помечено по сентинелу %d, переприменено %d, уже актуально %d\n",
		appliedSQL, skippedSentinel, repaired, upToDate)
	return nil
}

// assertSchemaSentinels — финальная проверка: все ожидаемые объекты на месте.
// Неполная схема → ошибка шага (а не WARN), иначе bootstrap падает позже
// на createAppVersion с «отношение … не существует».
func assertSchemaSentinels(c *Ctx) error {
	var missing []string
	for _, m := range migrations {
		tables := append([]string{}, m.ExpectTables...)
		if m.ExpectTable != "" {
			tables = append(tables, m.ExpectTable)
		}
		for _, table := range tables {
			q := fmt.Sprintf(
				"SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='%s' LIMIT 1",
				table)
			if !psqlTrue(c, q) {
				missing = append(missing, "таблица "+table)
			}
		}
		cols := append([]string{}, m.ExpectColumns...)
		if m.ExpectColumn != "" {
			cols = append(cols, m.ExpectColumn)
		}
		for _, col := range cols {
			parts := strings.SplitN(col, ".", 2)
			q := fmt.Sprintf(
				"SELECT 1 FROM information_schema.columns WHERE table_name='%s' AND column_name='%s' LIMIT 1",
				parts[0], parts[1])
			if !psqlTrue(c, q) {
				missing = append(missing, "колонка "+col)
			}
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("схема БД неполная, отсутствует: %s\n"+
			"createAppVersion/деплой упадут на этих объектах.\n"+
			"Проверьте: sudo -u postgres psql -d %s -c '\\dt'",
			strings.Join(missing, ", "), c.O.DBName)
	}
	return nil
}

// migrationStates — отчёт для --info/диагностики: какие миграции применены.
func migrationStates(c *Ctx) string {
	if !psqlTrue(c, fmt.Sprintf(
		"SELECT 1 FROM information_schema.tables WHERE table_schema='public' AND table_name='%s' LIMIT 1",
		migrationsTable)) {
		return "таблица " + migrationsTable + " отсутствует (миграции не применялись)"
	}
	s, err := psqlQ(c, fmt.Sprintf(
		"SELECT name || ' | ' || source FROM %s ORDER BY name", migrationsTable))
	if err != nil {
		return "ошибка чтения " + migrationsTable + ": " + err.Error()
	}
	return strings.TrimSpace(s)
}
