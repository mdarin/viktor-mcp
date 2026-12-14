# viktor

[![ci](https://github.com/mdarin/viktor-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/mdarin/viktor-mcp/actions/workflows/ci.yml)
[![release](https://github.com/mdarin/viktor-mcp/actions/workflows/release.yml/badge.svg)](https://github.com/mdarin/viktor-mcp/actions/workflows/release.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/mdarin/viktor-mcp.svg)](https://pkg.go.dev/github.com/mdarin/viktor-mcp)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go&logoColor=white)](https://go.dev)

viktor — персональный агентный слой поверх [Vikunja](https://vikunja.io):
MCP-сервер на Go, который превращает канбан-трекер в рабочую среду
AI-агента. Это уже не тонкий клиент и не дроп-ин замена
[vikunja-mcp](https://github.com/ivantohelpyou/vikunja-mcp) — проект вырос
из hard fork'а (Python, FastMCP) в самостоятельную систему с собственной
архитектурой; история и политика синхронизации с апстримом —
[ADR 0002](docs/adr/0002-hard-fork-policy.md).

Что делает viktor поверх «голого» трекера:

- **Полный CRUD трекера** — 116 tools: задачи, проекты, комментарии, метки,
  канбан, вью, команды, шаринг, handoff-очередь (assignment queue).
- **Детерминированный скоринг дня (`today_*`)** — ранжирование и кластеризация
  открытых задач по интентам с объяснимой why-трассой; настраиваемые веса;
  таксономия откладывания (dread/waiting/blocked) с эскалацией; weekly
  kill-list; непрерывный вектор целей карточки (goals-маркер, card #854).
  Никакого LLM — воспроизводимо и тестируемо.
- **FSM-жизненный цикл карточек** — claim → in_progress → submit_for_review →
  verify_review (семантическая сверка git-диффа с задачей) → done; stalled
  детект и возврат через watchdog.
- **Семантическая память проектов** — Qdrant-индекс задач, комментариев,
  коммитов и файлов репо; гибридный поиск (точный + векторный), repo-scoped
  фильтрация, orphan-чистка и full-rescan через `doctor`; CLI `viktor memory`.
- **Семантический MMU** — memory-подобный слой сессий агента (ADR 0005):
  страницы в Qdrant с tier'ами, fault-детекция с журналом в трекере,
  working set с витриной в Vikunja, prefetch по графу зависимостей задач,
  two-stage гибридный поиск (`mmu_search`) и детерминированная модель
  стоимости восстановления страниц. См. [раздел ниже](#семантический-mmu-adr-0005).
- **Эпическая траектория (ADR 0006)** — операторы удержания агента на
  цели эпика: baseline + target-якоря при claim, `trajectory_check`
  (кумулятивный дифф против живых якорей), step-вердикт при done
  подзадачи, дрейф-журнал в Vikunja с дедупом, откалиброванные пороги
  и MMU-замыкание (цель и дрейф как страницы сессии, подсказки
  траектории рядом с сигналом). Всё advisory — никогда не гейт.
  См. [раздел ниже](#эпическая-траектория-adr-0006).
- **Устойчивость** — offline shadow-mode (append-only журнал операций +
  локальное зеркало, авто-replay при возврате связи), ретраи/rate-limit в
  клиенте, честные деградации вместо падений.

Итог — один статический бинарник (stdio MCP + CLI) вместо uv/Python/uv cache
prune.

## Структура

```
cmd/viktor/          точка входа: stdio MCP-сервер + CLI (memory, watchdog, version)
internal/config/     конфигурация: env + JSON-файл, multi-instance, секреты
internal/client/     REST-клиент Vikunja (auth, ретраи, rate-limit, читаемые ошибки, пагинация, NullTime)
internal/scoring/    детерминированный scoring-движок (веса today_*, defer-политика, goals-вектор; без LLM)
internal/tools/      реестр MCP-инструментов: имя → схема → handler (116 namespaced)
internal/fsmstate/   FSM карточек (claim/submit/verify, idempotent request_id)
internal/memory/     семантическая память: Qdrant-индексатор, doctor, ghost-свит
internal/mmu/        семантический MMU сессий: страницы, tiers, faults, prefetch, translator (ADR 0005)
internal/trajectory/ дрейф-журнал траектории эпика: выделенный проект Vikunja, дедуп, сводки (ADR 0006)
internal/history/    BM25-индекс истории задач (ParadeDB pg_search, ILIKE-fallback)
internal/reflection/ журнал рефлексии на PostgreSQL
internal/syncd/      демон периодических синхов memory+history
internal/shadow/     offline shadow-режим: append-only журнал + зеркало + replay
internal/verifier/   семантическая верификация git-диффа против задачи
internal/watchdog/   детект stalled in_progress-задач
internal/server/     сборка MCP-сервера, slog-наблюдаемость
docs/adr/            архитектурные решения
```

## Сборка и установка

Из каталога модуля:

```bash
make build   # bin/viktor
make test
make lint    # golangci-lint
make ci      # lint + vet + test + build
make install # bin/viktor → ~/.local/bin/viktor
```

Из корня монорепозитория (`my-mcp`), как все модули воркспейса:

```bash
go -C viktor build -o bin/viktor ./cmd/viktor
go -C viktor test ./...
```

Установка одним бинарником:

```bash
go install viktor/cmd/viktor@latest   # если модуль опубликован
make install                          # локальная сборка в ~/.local/bin
```

Релизные артефакты: GitHub workflow `.github/workflows/release.yml` собирает
статические бинарники (darwin/linux, amd64/arm64) по тегу `v*`.

## Smoke-проверка протокола вручную

```bash
printf '%s\n%s\n%s\n' \
  '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"0"}}}' \
  '{"jsonrpc":"2.0","method":"notifications/initialized"}' \
  '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' \
  | VIKUNJA_URL=http://localhost:13456 VIKUNJA_TOKEN=tk_... ./bin/viktor
```

Вторая строка ответа — 116 инструментов.

## Конфигурация

Два источника, приоритет на ключ — env поверх файла:

1. **env** (как раньше): `VIKUNJA_URL`/`VIKUNJA_TOKEN` → инстанс `default`;
2. **JSON-файл**: путь из `VIKUNJA_CONFIG`, по умолчанию `~/.config/viktor/config.json`:

```json
{
  "default_instance": "main",
  "instances": {
    "main": {"url": "http://localhost:13456", "token": "tk_...", "timeout": "30s", "rate_limit": 10},
    "work": {"url": "https://work.example.com", "token": "tk_..."}
  }
}
```

Именованные инстансы также задаются env: `VIKUNJA_<ИМЯ>__URL`, `VIKUNJA_<ИМЯ>__TOKEN`
(и опционально `__TIMEOUT`, `__RATE_LIMIT`). Активный инстанс — `VIKUNJA_DEFAULT_INSTANCE`
или `default_instance` из файла; переключение в рантайме — tool `instance_switch`.

### Секция memory (опциональна)

Семантическая память (ADR 0003): `memory_search`/`memory_status` и CLI
`viktor memory sync|status|doctor`. Без секции инструменты отвечают
`{supported:false}`, CLI — ошибку с подсказкой:

```json
{
  "memory": {
    "qdrant_url": "http://localhost:16333",
    "ollama_url": "http://localhost:11434",
    "embed_model": "bge-m3",
    "collection": "viktor_tasks",
    "qdrant_api_key": "<если инстанс защищён ключом>",
    "hybrid_policy": "strict-slots",
    "git_enrich": {"main": "/path/to/repo"}
  }
}
```

`git_enrich` — карта инстанс → путь к git-репо: история коммитов
инстанса (`#<task_id>` в сообщениях) попадает в память задачи.
Пропущенные поля берут дефолты (`bge-m3`, `viktor_tasks`, localhost).
CLI-приоритет: флаг > `VIKTOR_MEMORY_*` env > секция `memory`.

Дополнительно: `full_sync_hours` (шаг полного пересканирования,
дефолт 24; card #836), `file_patterns` (какие файлы репо индексировать,
дефолт `["*.md"]`; card #842), `hybrid_policy` — порядок слияния
`search_hybrid`: `strict-slots` (дефолт, точные результаты сверху) или
`memory-first` (семантические строки в голове; card #841). Ответ
`search_hybrid` содержит `sources: {exact, memory, merged}` — сколько
строк дал каждый источник после дедупликации.

### Секция history (опциональна, card #867)

Лексический (BM25) поиск истории: tool `search_history` и CLI
`viktor history sync|status`. Корпус — заголовки+описания задач и
комментарии (тот же, что у семантической памяти, но ретрив BM25 через
ParadeDB: точные коды ошибок, имена переменных, ID). Без секции tool
отвечает `{supported:false}`, CLI — ошибку с подсказкой:

```json
{
  "history": {
    "pg_dsn": "postgres://viktor:PASSWORD@localhost:15432/viktor"
  }
}
```

```sh
viktor history sync          # дельта с прошлого запуска
viktor history sync -full    # полное пересканирование + чистка строк исчезнувших задач
viktor history status        # сколько доков в индексе
```

Если расширение `pg_search` недоступно (не ParadeDB или версия с другим
API), поиск автоматически падает в ILIKE-режим и помечает ответ
`mode: "ilike"`. CLI-приоритет: флаг `-dsn` > `VIKTOR_HISTORY_PG_DSN`
env > секция `history`.

#### Автоматизация синхов: `viktor syncd` (card #880)

Дельта-синхи обеих проекций без cron-зоопарка: один демон, один тик
гоняет `memory.Sync` и `history` последовательно; полные пересканирования
(чистка «призраков» удалённых задач) — раз в `-full-interval`. Ошибка
одного индекса не валит второй — она попадает в отчёт тика полями
`memory_error` / `history_error`. Если memory или history не сконфигурированы,
соответствующий синх просто отключается (строка-причина в каждом тике);
не сконфигурированы оба — ошибка старта.

```sh
viktor syncd                        # цикл: дельта каждые 15m, фулл каждые 24h
viktor syncd -interval 5m -full-interval 6h
viktor syncd -instance my-instance  # не default-инстанс
viktor syncd -once                  # один тик обоих индексов и выход (cron-режим)
viktor syncd -once -full            # то же с полным пересканированием (ночной cron)
viktor service -log-file syncd.log  # Windows: запуск как службы (SCM), см. ниже
```

Тик печатает JSON-отчёт в stdout (тот же формат, что у `memory sync` /
`history sync`), служебные строки — в stderr. Завершение — по SIGTERM/SIGINT,
штатно: текущий тик доезжает, процесс выходит 0.

Защита от параллельного запуска: flock на
`~/.local/state/viktor/syncd/<instance>.lock` — второй syncd с тем же
инстансом завершится с сообщением «another instance holds the lock».

Готовые юниты:

- macOS: `deploy/launchd/com.viktor.syncd.plist` (LaunchAgent,
  `KeepAlive` + перезапуск при падении);
- Linux: `deploy/systemd/viktor-syncd.service` (user-unit,
  `Restart=on-failure`);
- Windows (рекомендуется): `deploy/windows/install-syncd-service.ps1` —
  нативная Windows-служба `viktor-syncd` (подкоманда `viktor service`,
  `golang.org/x/sys/windows/svc`): session 0, автозапуск при загрузке
  (delayed-auto), авторестарт при сбоях (SCM recovery), graceful stop по
  SCM Stop/Shutdown. Установка — в терминале **от администратора**, тем же
  пользователем, чьи конфиг/state используются:

  ```powershell
  powershell -ExecutionPolicy Bypass -File deploy\windows\install-syncd-service.ps1 `
    -BinaryPath C:\path\to\viktor.exe
  ```

  Скрипт идемпотентен: копирует конфиг в
  `%ProgramData%\viktor-syncd\config.json` (ACL: SYSTEM + Administrators —
  оригинал `%AppData%\viktor\config.json` user-only, LocalSystem его не
  читает), удаляет старый scheduled task, регистрирует службу
  (`sc failure … restart/60000` ×3, reset 86400) и запускает. Лог —
  `%USERPROFILE%\viktor-syncd.log`. После правки оригинального конфига
  перезапустите скрипт, чтобы обновить копию.

  Служба работает как LocalSystem, но разделяет данные установившего
  пользователя через флаги → env: `-config` (VIKUNJA_CONFIG), `-state-home`
  (XDG_STATE_HOME — те же лок/курсоры в `%LocalAppData%`), `-repo`
  (VIKTOR_MEMORY_GIT_REPO — корень файлового скана: SCM запускает процессы
  с cwd=system32, поэтому корень задаётся явно). Первый тик — полный
  (ghost cleanup): сужение `-repo` относительно прежнего охвата удалит
  файловые чанки вне нового корня. Управление:
  `sc query/stop/start viktor-syncd`, `sc qfailure viktor-syncd`. Штатный
  `sc stop` выходит с кодом 0 и не триггерит авторестарт; краш/ненулевой
  exit — рестарт через 60 с.

- Windows (альтернатива): `deploy/windows/install-syncd.ps1` (Task
  Scheduler, запуск при логоне с задержкой `-StartupDelaySeconds` 60 с,
  автоперезапуск, лог в `%USERPROFILE%\viktor-syncd.log`):

  ```powershell
  powershell -ExecutionPolicy Bypass -File deploy\windows\install-syncd.ps1 `
    -BinaryPath "$env:USERPROFILE\.local\bin\viktor.exe" `
    -WorkingDirectory "C:\path\to\viktor\repo"
  ```

  Interactive-таск уязвим к сессионным событиям (логоф гасит таск,
  unlock/reconnect не перезапускает) — для постоянного фона предпочтительна
  служба. `-WorkingDirectory` — также корень файлового скана memory
  (fallback GitRepo = cwd), выбирать осознанно.

Юниты macOS/Linux и Windows-таск запускают `viktor syncd` из рабочего
каталога, где лежит `.env` с секциями `memory` и `history`; пути к бинарнику
и каталогу поправьте под себя (метки `CHANGE_ME` в plist).

#### Windows (card #939)

Бинарник кросс-платформенный; установка:

1. `go install github.com/mdarin/viktor-mcp/cmd/viktor@latest` — или
   скачать готовый `viktor-windows-*.exe` из GitHub releases и положить
   в каталог из `PATH`.
2. Конфиг: `%AppData%\viktor\config.json` (инстанс, токены), `.env`
   с секциями `memory`/`history` — в рабочий каталог, как на unix.
3. Состояние (FSM, курсоры синхов, shadow-очередь):
   `%LocalAppData%\viktor\state\...`.
4. Автозапуск syncd — служба: `deploy\windows\install-syncd-service.ps1`
   (elevated, см. раздел «Автоматизация синхов»); альтернатива —
   `install-syncd.ps1` (Task Scheduler).

Единственная внешняя зависимость в PATH — **git** (нужен `verify_review`,
`trajectory_check` и step-вердиктам; на macOS ставится с Xcode Command
Line Tools, на Windows — Git for Windows). Без git соответствующие
операторы деградируют по общему паттерну `{supported:false}`, остальные
не затронуты.

На unix пути прежние: конфиг `~/.config/viktor/`, состояние
`~/.local/state/viktor/` (XDG-переменные приоритетны).

> **Проверено на реальной Windows-машине (2026-12-05/06, карточки
> mcp/viktor #1–#3, #7, #8, Windows 11 ru-RU):** сборка + все 16 пакетов
> тестов ok; `syncd -once` отчитался по обоим индексам; MCP stdio-сессия —
> 115 инструментов; служба `viktor-syncd` — лог растёт, лок удерживается,
> history-синк идёт через постоянный туннель warp-bridge; полный
> memory-синк успешен на реальном backlog (тик 2026-12-06 18:30:
> `ok=true`, 601 апсерт, курсор зафиксирован).
> Особенности Windows-развёртывания (все наблюдалось вживую):
> - PowerShell 5.1 читает BOM-less `.ps1` как ANSI (CP1251 на ru-RU):
>   UTF-8 em-dash превращается в smart quote и ломает парсинг — скрипты
>   установки держать ASCII-only;
> - icacls не резолвит `BUILTIN\Administrators` на локализованной Windows —
>   ACL по well-known SID (`*S-1-5-18` SYSTEM, `*S-1-5-32-544` Administrators);
> - user-only ACL конфига (`icacls /inheritance:r`) не читается LocalSystem —
>   служба использует копию в `%ProgramData%\viktor-syncd`;
> - обёртка `cmd /c` с редиректом требует внешней пары кавычек вокруг всего
>   payload, иначе cmd срезает кавычки exe/лога (таск выходит с кодом 1);
> - Go `Process.Signal` на Windows поддерживает только Kill — graceful
>   останов службы делается отменой ctx, не сигналом;
> - **переиспользованное idle-соединение из LocalSystem-службы к LAN-хосту
>   (Ollama) умирает mid-request** (`wsarecv WSAETIMEDOUT`), тогда как
>   первый запрос на свежем соединении всегда проходит; у пользовательских
>   процессов переиспользование работает. Ollama-клиент поэтому использует
>   свежее соединение на каждый батч (`DisableKeepAlives`);
> - **атомарный save (tmp + rename) на Windows требует retry rename ~1 с**:
>   антивирус/индексатор кратковременно держит только что созданный файл,
>   и `MoveFileEx` поверх существующего падает с Access denied (не проблема
>   прав);
> - **чекпойнт state после каждого embed-батча**: падение тика не теряет
>   уже проэмбедженную работу, следующий тик продолжает с места обрыва.
>   Актуальный state memory — `%LOCALAPPDATA%\viktor\memory\default\sync.json`
>   (БЕЗ сегмента `\state\`); старые копии иной схемы путей могут лежать
>   рядом — мониторить нужно актуальный файл (mtime, число хэшей, cursor);
> - **файловый индекс ограничен `maxFiles=1000`** (защита от monorepo,
>   card #842): walk берёт первые 1000 md-файлов по алфавиту, полный тик
>   ghost-cleanup'ом удаляет хэши/точки файлов вне walk (`skipped_files`
>   в отчёте). Backlog-тик на CPU-эмбеддере может идти 25+ минут — это
>   норма, тики не валят цикл;
> - **все сетевые вызовы ограничены таймаутами** (PG connect 10 с / запрос
>   30 с, Ollama 300 с, Qdrant 60 с, Vikunja 30 с): потерянный ответ в
>   туннеле даёт ошибку в отчёте тика, а не вечное зависание;
> - диагностика зависшего тика: `-debug-stacks` у подкоманды `service`
>   (свитч `-DebugStacks` установщика) — дамп всех горутин в лог каждые
>   30 с + построчный прогресс батчей; в продакшене выключать (раздувает лог).


#### Секция repowise (опциональна)

Опциональный digest change-risk в `verify_review` (не блокирующий):

```json
{
  "repowise": {
    "cli": "repowise",
    "repo": "/path/to/repo",
    "timeout": "90s"
  }
}
```

Без секции `verify_review` ведёт себя как раньше. С секцией к вердикту
добавляется `change_risk` (`risk_percentile`, `review_priority`,
`findings`) из локального CLI `repowise risk --format json`; недоступный
CLI / нет индекса / таймаут деградируют в строку `"status": "unavailable"`
в дайджесте — вердикт и гейт не меняются.

| Переменная                | Обязательна | По умолчанию          | Описание                                   |
|---------------------------|-------------|-----------------------|--------------------------------------------|
| `VIKUNJA_URL`             | да*         | —                     | Базовый URL Vikunja (инстанс `default`)    |
| `VIKUNJA_TOKEN`           | да*         | —                     | API-токен (Bearer)                         |
| `VIKUNJA_CONFIG`          | нет         | `~/.config/viktor/config.json` | Путь к JSON-конфигу               |
| `VIKUNJA_DEFAULT_INSTANCE`| нет         | `default`             | Активный инстанс при старте                |
| `VIKUNJA_TIMEOUT`         | нет         | `30s`                 | Таймаут HTTP-запросов                      |
| `VIKUNJA_RATE_LIMIT`      | нет         | без лимита            | Запросов/сек на клиент (token bucket)      |
| `VIKUNJA_TOOL_TIMEOUT`    | нет         | `60` (сек)            | Таймаут одного вызова инструмента          |
| `VIKUNJA_LOG_LEVEL`       | нет         | `info`                | Уровень slog (JSON в stderr)               |
| `VIKUNJA_AGENT`           | нет         | —                     | Идентичность из `agents` инстанса: сервер действует под её токеном |
| `VIKTOR_BOT_NAME` / `VIKTOR_BOT_TOKEN` | нет | —        | Регистрация bot-токена на default-инстансе (алиасы `VIKUNJA_BOT_*`) |

\* либо полный инстанс в файле конфигурации.

### Bot-идентичность (card #616)

Инструменты `bot_*` управляют bot-пользователями Vikunja и минтят им
API-токены. Upstream исключает группы `user_*` и `tokens` из
API-токен-авторизации, поэтому `bot_create`/`bot_delete`/`bot_token_create`
работают только по JWT-сессии владельца бота (с API-токеном — 401).
Полученный токен регистрируется в конфиге:

```json
{
  "instances": {
    "main": {
      "url": "http://localhost:13456", "token": "tk_operator...",
      "agents": {"bot-viktor-mcp": "tk_bot_..."}
    }
  }
}
```

Env-сокращение `VIKTOR_BOT_NAME`/`VIKTOR_BOT_TOKEN` (алиасы
`VIKUNJA_BOT_*`) регистрирует ту же запись на default-инстансе.
Сервер никогда не выбирает bot-токен автоматически: без `VIKUNJA_AGENT`
он действует под операторским `token`, с `VIKUNJA_AGENT=<имя из agents>`
— под указанной идентичностью (bot-токен видит только расшаренные
проекты). Шаринг проектов боту — обычными `project_share*`.

Файл конфига с токенами должен иметь права `0600` — при более широких правах
сервер предупреждает в stderr при старте. Токены никогда не попадают в логи;
`instance_list` возвращает только факт наличия токена (`token_set`).

### Типовые ошибки конфигурации (card #839)

Невалидный конфиг валидируется при старте: сервер печатает точное имя
поля и ожидаемый тип в stderr и завершается с exit 1. Частые ловушки:

1. **Длительность как число.** Все timeout'ы (`instances.*.timeout`,
   `repowise.timeout`, env `VIKUNJA_TIMEOUT`) — строки-дюрации:
   `"timeout": "90s"`, а не `"timeout": 90`. Ошибка:
   `field "repowise.timeout": expected duration string (e.g. "90s"), got number`.
2. **Число в строковом поле** (например, `memory.qdrant_url: 123`):
   `field "memory.qdrant_url": expected string, got number`.
3. **Dim mismatch памяти**: модель эмбеддинга (`memory.embed_model`)
   даёт иную размерность, чем существующая Qdrant-коллекция — sync
   падает на старте с внятной ошибкой (см. `memory --status`), точек
   индекс не трогает.
4. **Скрытые soft-delete**: удалённые задачи Vikunja скрывает из API,
   но ghost-чанки остаются в индексе до `memory sync -full`. Диагностика
   — `viktor memory doctor` (card #837): свипает коллекцию по живым
   task_id, печатает сирот по chunk_type с примерами payload; удаление
   — только с `-prune` (по умолчанию dry run): `viktor memory doctor -prune`.

## Семантический MMU (ADR 0005)

MMU (memory management unit) — сессионный слой над трекером: то, с чем
агент работает прямо сейчас, живёт в Qdrant как **страницы**, а долгая
память осталась в `internal/memory` (неизменяемая проекция — MMU не
пишет в неё и не читает, только структурные интерфейсы).

- **Страницы и tiers** — `internal/mmu`: страница (`task-<id>`,
  `tool-…`, thought) в собственной Qdrant-коллекции; tier
  (`pinned`/`cached`/`cold`) — payload-поле, отдельные коллекции не
  нужны; tier-операции promote/evict с кандидатами по стоимости
  (`recovery_cost = base[source] × (1 + runes/4000)`, детерминированная
  эвристика, first-write-wins).
- **Fault-детекция** — повторный запрос вытесненной страницы перехватывается
  в реестре инструментов: fault журналируется в выделенный проект Vikunja
  («viktor-mmu-faults»), дорогие страницы auto-pinned. Деградация — по
  паттерну `{supported:false}`/no-op, путь вызова инструментов не падает.
- **Working set + витрина** — источник истины — локальный SQLite
  (`internal/mmu/workingset.go`); витрина синхронизируется в задачу
  проекта «viktor-mmu-workingset» (merge-sync). `SessionRestore`
  возвращает set и tiers после «перезапуска процесса» без реконструкции
  диалога.
- **Prefetch по графу задач** — обход blocking/blocked-связей на 2
  уровня (детерминированный, с why-трассами) подсказывает страницы
  заблокированных задач; полезность prefetch считается по журналу
  решений против access log (окно k шагов) и видна в `mmu_status`
  (`hit_rate_contribution`).
- **Two-stage поиск** — `mmu_search`: RRF-слияние лексической половины
  (history BM25) и векторной (memory semantics) в Go → candidate set →
  точный запрос по ключам в Qdrant; TLB-кэш трансляций (TTL 30s, cap
  128); деградация по половинам. На golden-наборе two-stage бьёт чистый
  векторный канал (hit@1 0.92 vs 0.67) — `docs/MMU-ACCURACY.md`.
- **Политики замещения** — воспроизводимый harness траекторий
  (`internal/mmu/harness.go`, фиксированные сиды): LRU, GDSF, cost-aware,
  predictor+cost. Эксперимент (docs/SEMANTIC-MMU-RESULTS.md): предсказание
  по графу задач окупается на лаговых траекториях (+12 п.п. hit rate
  против cost-aware), политика по умолчанию — predictor+cost; горячая
  коллекция не нужна (payload-фильтры достаточны).

Все 20 карточек темы (MMU-0…MMU-6.4) закрыты; live e2e против реального
Qdrant и Vikunja — зелёные (`go test ./internal/mmu -run TestLiveE2E`).

## Эпическая траектория (ADR 0006)

Траектория — контрольная петля вокруг эпика: Epic = желаемое состояние
(якоря из title/description), подзадачи = шаги, операторы сверяют diff с
целью. Семантика строго **advisory** (ADR 0006 §1): вердикт — данные для
агента, дрейф никогда не блокирует переходы и не создаёт Shadow Task.

- **Baseline + target-якоря** — claim эпика (карточка с `subtask`-связями)
  замораживает baseline SHA репо и снапшот якорей `Anchors(title, desc)`
  в SQLite (`internal/fsmstate`, таблица `trajectory`) — переживает
  рестарт; re-claim обновляет якоря, но не baseline (описание эпика
  изменилось → цель изменилась, но стартовая позиция — факт).
- **`trajectory_check`** — кумулятивный дифф `baseline...HEAD` (merge-base)
  против **живых** якорей эпика: semantic/exact скоры, per-anchor
  coverage (covered/missed с текстами). Все отказы →
  `{supported:false}` — путь инструментов не падает.
- **Step-вердикт** — done подзадачи эпика прикладывает `step_trajectory`:
  дифф шага против якорей подзагачи; шаги — append-only история
  (`trajectory_steps`). Задачи вне эпика — поведение без изменений.
- **Дрейф-журнал** (карточка #1697) — дрейф-события копятся в выделенном
  проекте «viktor-trajectory-drifts» (метка `drift`): дедуп по
  (kind, task, хеш множества непокрытых якорей) — повтор дрейфа
  инкрементирует `occurrences: N` и добавляет комментарий, карточки не
  плодятся; сводка по эпику — только при первом дрейфе. Недоступный
  трекер → no-op.
- **Калибровка** (карточка #1698) — ретроспективный прогон по 20 закрытым
  карточкам темы MMU: semantic min=0.60 med=0.66 (все «не в дрейфе»),
  exact min=0.03 (ненадёжен, прецедент #886), порог **0.55**.
  Воспроизводимо: `TestLiveTrajectoryCalibration -update-calibration`,
  отчёт — [docs/TRAJECTORY-CALIBRATION.md](docs/TRAJECTORY-CALIBRATION.md).
- **MMU-замыкание** (карточка #1699) — claim эпика пинит target-страницу
  сессии (`task-<epic>`, переживает вытеснение); дрейф касается
  fault-подобной страницы; рядом с каждым дрейф-вердиктом —
  `trajectory_hints` (граф subtask/blocking/blocked: какие задачи
  продолжают траекторию); `mmu_status` показывает счётчики
  `drifts_recorded` / `drifts_deduped` / `drifts_hinted`.

Все 7 карточек темы (#1693–#1699) закрыты и запушены.

## Подключение как MCP-сервер

Пример для [opencode](https://opencode.ai) (`~/.config/opencode/opencode.json`):

```json
{
  "mcp": {
    "vikunja": {
      "type": "local",
      "command": [
        "/Users/mikhail/.local/bin/viktor"
      ],
      "enabled": true,
      "environment": {
        "VIKUNJA_URL": "http://localhost:13456",
        "VIKUNJA_TOKEN": "tk_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"
      }
    }
  }
}
```

- `type: local` — stdio-транспорт, бинарник запускается локально;
- `environment` — переменные выше; токен Vikunja создаётся в UI: Settings → API Tokens;
- путь в `command` — куда установлена сборка `bin/viktor`.

Для Claude Desktop аналогично (`claude_desktop_config.json`, секция `mcpServers`):

```json
{
  "mcpServers": {
    "vikunja": {
      "command": "/usr/local/bin/viktor",
      "env": {
        "VIKUNJA_URL": "http://localhost:13456",
        "VIKUNJA_TOKEN": "tk_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"
      }
    }
  }
}
```

## Tool surface

116 namespaced-инструментов — полный перенос upstream `main` (`task_*`, `project_*`, `today_*`, `batch_*`, `kanban_*`, `view_*`, `label_*`, `comment_*`, `teams_*`, `search_*`, `instance_*`, `ctx_*`, `config_*`, `cal_add_event`, `assign_*`, `triage_*`) + `task_batch_get` (конкурентные чтения), `project_share_team` (шаринг на команды), группа памяти (`memory_*`, `search_hybrid`, `search_history`), MMU (`mmu_status`, `mmu_search`) и траектория (`trajectory_check`).

Golden-тест фиксирует снапшот сёрфейса (`internal/tools/testdata/golden.json`) и падает при любом дрейфе; обновление после намеренного изменения:

```bash
go test ./internal/tools -update-snapshot
```

### Полная таблица инструментов

Таблица ниже генерируется из `internal/tools/testdata/golden.json` и проверяется
тестом на дрейф (`go test ./internal/tools -run TestToolsDocTable -update-doc`):

<!-- tools:begin -->
| Инструмент | Описание |
|---|---|
| `assign_apply` | Claim and complete a handoff item from the assignment queue |
| `assign_queue` | Check the assignment queue for pending handoff items |
| `batch_assign_buckets` | Bulk assign tasks to kanban buckets |
| `batch_complete_by_label` | Complete all tasks with a matching label |
| `batch_create_labels` | Create multiple labels, skipping existing ones |
| `batch_create_tasks` | Create multiple tasks at once with labels and relations |
| `batch_label_to_buckets` | Move tasks to buckets based on their labels |
| `batch_move_by_label` | Move all tasks with a matching label to a bucket |
| `batch_relabel` | Bulk update labels on multiple tasks |
| `batch_reorder_tasks` | Set positions for multiple tasks in a view |
| `batch_update_tasks` | Update multiple tasks at once |
| `board_audit` | Check a project's kanban board against its profile (missing/extra columns, done bucket, counts); hygiene:true adds the tracker-git cross-check: done cards without a card #N commit and recent commits without a card reference (best-effort, dry-run) |
| `bot_create` | Create a bot user (username must start with 'bot-') |
| `bot_delete` | Delete a bot user permanently |
| `bot_disable` | Disable a bot user (status=2); revokes its tokens' access immediately |
| `bot_list` | List bot users owned by the authenticated operator |
| `bot_token_create` | Mint a long-lived API token for a bot user (returned once) |
| `cal_add_event` | Add an event to the calendar by creating a labeled task |
| `claim_task` | Atomically claim a task for in_progress work with request_id idempotency (FSM) |
| `comment_add` | Add a comment to a task |
| `comment_delete` | Delete a comment |
| `comment_list` | List comments on a task |
| `comment_recent` | Recent comments across all tasks |
| `comment_update` | Update a comment |
| `config_delete` | Delete a config key |
| `config_get` | Read a config value |
| `config_list` | List all config keys |
| `config_set` | Write a config value |
| `config_update` | Update an existing config value |
| `ctx_get` | Get the current default instance and project context |
| `ctx_set` | Set default instance and project for subsequent queries |
| `fsm_state` | Report or change the FSM state of a task; forbidden transitions are rejected |
| `get_task_context` | Task context budgeted by its FSM state (only status-relevant fields) |
| `instance_check_health` | Check if a Vikunja API token is valid |
| `instance_connect` | Add and connect a new Vikunja instance |
| `instance_disconnect` | Remove a configured Vikunja instance |
| `instance_list` | List all configured Vikunja instances |
| `instance_rename` | Rename a configured instance |
| `instance_switch` | Switch to a different Vikunja instance |
| `kanban_create_bucket` | Create a kanban bucket |
| `kanban_delete_bucket` | Delete a kanban bucket; tasks may move to another bucket |
| `kanban_get` | Get the kanban view for a project |
| `kanban_list_buckets` | List kanban buckets in a view |
| `kanban_setup` | Set up a kanban board with exactly the requested columns, one call, idempotent |
| `kanban_sort_bucket` | Re-sort all tasks in a bucket |
| `kanban_tasks_by_bucket` | Get tasks grouped by kanban bucket |
| `label_create` | Create a label |
| `label_delete` | Delete a label |
| `label_list` | List all labels |
| `memory_search` | Semantic search over project memory (Vikunja tasks, comments, repo commits). Use for 'why/зачем' questions and historical context; returns task_id/title/snippet/status/commits/chunk_type/repo; optional repo narrows to one indexed repo |
| `memory_status` | Semantic memory index status: points, cursor, embed model |
| `mmu_search` | Semantic TLB address translation (ADR 0005): query + project → RRF merge of history BM25 and memory semantics → exact pages in the MMU working-set collection; degrades by half, never blocks |
| `mmu_status` | Semantic MMU status (ADR 0005): working set size, page faults, prefetch usefulness — how many prefetched pages were really requested within k steps; the honest-usefulness data for the MMU experiment |
| `project_analyze` | Analyze project data to discover meaningful grouping dimensions |
| `project_create` | Create a project |
| `project_create_from_template` | Create a project from a template with exactly the requested kanban columns |
| `project_delete` | Delete a project and all its tasks permanently |
| `project_export` | Export a project (project + tasks + views + buckets + comments) or all projects (tasks only) as JSON for backup |
| `project_get` | Get project details |
| `project_import` | Import projects from an export file |
| `project_list` | List projects on the current instance |
| `project_list_all` | List projects across all configured instances |
| `project_setup` | Set up a project with buckets, labels, and tasks in one call |
| `project_share` | Share a project with a user; resolves user_id/username pair automatically (Vikunja needs both) |
| `project_share_team` | Share a project with a team, list team shares, or revoke access (action: share\|list\|revoke; permission 0=read 1=write 2=admin) |
| `project_update` | Update a project |
| `reflection_list` | List logged reflections for a task: goal_conflict, resolution, outcome, confidence. Use to recall why a task was resolved the way it was |
| `reflection_log` | Log a reflection: how a goal conflict (quality vs speed, follow-up incident) was resolved. Stores in the reflection journal (PostgreSQL) and optionally posts a human-readable task comment. Use after design decisions, trade-offs, and incident post-mortems |
| `search_all` | Search tasks and projects across instances |
| `search_all_tasks` | List tasks across instances with filters |
| `search_history` | Lexical (BM25) search over tracker history (task titles/descriptions and comments) indexed into ParadeDB by `viktor history sync`. Use for exact matches semantic memory_search is too fuzzy for: error codes, identifiers, variable names, task ids. Degrades to {supported:false} when no history DSN is configured or the database is down |
| `search_hybrid` | Hybrid search: exact task filtering plus top-K semantic hits from the memory index (source=memory); memory issues degrade to a note, never fail |
| `shadow_clear` | Remove already-synced entries from the shadow journal |
| `shadow_status` | Show shadow-mode state: online/offline, pending queue size, mirror root |
| `shadow_sync` | Probe the tracker and report shadow-queue synchronization state |
| `submit_for_review` | Move a claimed task to in_review after validating the git artifact |
| `task_add_label` | Add a label to a task |
| `task_assign_user` | Assign a user to a task |
| `task_batch_get` | Fetch multiple tasks concurrently, results in request order |
| `task_complete` | Atomically close a task: done, done bucket, verification GET |
| `task_create` | Create a task in a project |
| `task_create_relation` | Create a relation between two tasks |
| `task_delete` | Delete a task permanently |
| `task_get` | Get task details |
| `task_list` | List tasks in a project |
| `task_list_relations` | List relations of a task |
| `task_move` | Move a task to a different project |
| `task_query` | Query tasks by mode: focus, due-today, due-week, overdue, high-priority, urgent, unscheduled, summary |
| `task_set_position` | Move a task to a kanban bucket |
| `task_set_reminders` | Replace all reminders on a task |
| `task_unassign_user` | Remove a user from a task |
| `task_update` | Partially update a task; merges server-side so omitted fields keep their values |
| `teams_create` | Create a team (PUT semantics: creator becomes admin) |
| `teams_delete` | Delete a team permanently |
| `teams_list` | List all teams the authenticated user belongs to |
| `teams_member_add` | Add a user to a team by username |
| `teams_member_remove` | Remove a user from a team by username |
| `teams_search` | Search teams by name substring |
| `teams_update` | Update a team name or description |
| `today_actions` | Scored, clustered candidates for today under named intents, each with a numeric score and a why trace |
| `today_get_weights` | Read the current effective scoring weights |
| `today_reckoning` | Weekly kill list: tasks deferred N+ times, loudest first |
| `today_set_weights` | Retune deterministic scoring weights at runtime, per user |
| `today_snooze` | Defer a task with a mandatory reason; dread deferrals demand a date and escalate on return |
| `trajectory_check` | Advisory drift operator for epics: verify the cumulative diff baseline..HEAD against the epic's current anchors (coverage + semantic, never blocks; ADR 0006) |
| `triage_park` | Park a whole speculative project tree aside in one gesture; reversible, never deletes |
| `triage_parked` | List currently parked project trees |
| `verify_review` | Verify the submitted git diff against the task's semantic anchors in Qdrant (hybrid: similarity + exact matches); drift queues a Shadow Task |
| `view_create` | Create a view for a project |
| `view_delete` | Delete a view from a project |
| `view_get_tasks` | Get tasks via a specific view; kanban includes bucket info |
| `view_list` | List all views for a project |
| `view_set_position` | Set a task position within a list, gantt, or table view |
| `view_update` | Update a view title or filter |
| `watchdog_resume` | Return a stalled task to in_progress with an audit trail (who/when) |
| `watchdog_scan` | Stall FSM-tracked in_progress tasks that have seen no tracker activity beyond the threshold |
<!-- tools:end -->

## Непрерывные цели карточки (goals-маркер, card #854)

Карточка может объявить вектор целей в описании — невидимым HTML-комментарием
(паттерн как у маркера defer из `today_snooze`):

```
<!-- viktor:goals speed=0.9 quality=0.3 safety=0.7 scope=0.5 -->
```

- Оси: `speed`, `quality`, `safety`, `scope`, все 0..1; `0.5` — нейтральное
  значение и вклад в score не даёт. Отсутствующие оси считаются 0.5,
  карточка без маркера ранжируется ровно как раньше.
- Вклад детерминированный: `(value − 0.5) × 2 × вес_оси` (веса: quality 4,
  speed 3, safety 3, scope −2 — широкий scope слегка понижает срочность
  старта). Виден в why-trace `today_actions` как term `goals`.
- Неизвестные оси возвращаются в ответе `today_actions` в поле
  `goals_unknown_axes`; битый маркер (нечисловое значение известной оси)
  молча игнорируется, ранжирование не ломается.
- Поле `Engine.SpeedDamp` — зарезервированный детерминированный хук
  контекстной модуляции (0 = нет): гасит ось speed, будущая интеграция
  repowise-hotspot'ов станет его единственным писателем.
- Веса осей пока фиксированные константы, не `today_set_weights`: при
  ~десятках конфликтов в неделю калибровочных данных для настраиваемых
  весов нет.

## Offline mode (shadow)

Когда Vikunja недоступен (connection refused / DNS / TLS, но не HTTP-ошибки),
viktor не падает, а переключается в теневой режим:

- **Write** (`task_create`, `task_update`, `task_complete`, `task_add_label`,
  `comment_add`, `batch_create_tasks`, `batch_update_tasks`, `batch_relabel`,
  `batch_complete_by_label`) — операция дописывается в append-only журнал и
  возвращается ответ `{"shadowed": true, "shadow_id": "s-N", ...}` без ошибки.
- **Read** (`task_get`, `task_list`) — отдаётся локальное зеркало с пометкой
  `shadowed_data: true`; если карточки нет в зеркале — внятная ошибка
  «tracker unreachable».
- Остальные инструменты при offline отвечают ошибкой «not supported offline».

Состояние хранится в `~/.local/state/viktor/shadow/<instance>/`:
`queue.jsonl` (append-only журнал операций: `{shadow_id, ts, op, project_id,
payload, status, remote_id}`) и зеркала `projects/<id>-<slug>/`
(`project.md` — читаемое рендер-зеркало, `tasks/*.json` — снапшоты).

Синхронизация (`shadow_sync` или автоматически при первом успешном вызове
после восстановления связи): журнал реплеится по порядку. `create` дедуплицируется
по fingerprint (project + title + due_date), `update` мержится по полям, при
конфликте (карточку меняли на трекере после записи в журнал) локальные правки
применяются, но конфликт фиксируется в отчёте. Ответ — структурированный отчёт
`{replayed, created, updated, completed, labels, comments, deduplicated,
deleted_shadowed, pending, conflicts, failed}`. Внесённые на доску теневые
карточки удаляются из зеркала, `project.md` перегенерируется, пустые зеркала
проектов удаляются. `shadow_status` показывает режим и очередь, `shadow_clear`
вычищает synced-записи журнала.

## Live-интеграция и ловушки Vikunja v2.7.1

Сервер проверен против реального Vikunja v2.7.1 (ранее v2.6.0). Нестандартности, учтённые в клиенте:

- **Создание задач и проектов — только `PUT`**: `POST /projects/{id}/tasks` и
  `POST /projects` возвращают `405 Method Not Allowed`. Клиент использует `PUT`.
- **Позиции задач**: только `POST /tasks/{id}/position` (единственное число).
  Варианты `PUT/PATCH` и `/positions` возвращают 404. Тело:
  `{"project_view_id", "task_id", "bucket_id"}`.
- **done-бакет**: при закрытии задачи bucket не переключается автоматически;
  `task_complete` ищет/создаёт колонку done (`done_bucket_id` у kanban view) и
  переносит задачу туда, затем сверяет результат контрольным GET.
- **Пользователи**: `GET /users/{id}` → 404; поиск только `GET /users?s=<точный
  username>`. Поэтому `project_share` резолвит `user_id` по точному username.
- **Шаринг**: повторный шаринг пользователю с доступом → HTTP 409 с кодом 7002
  (трактуется как уже-имеет-доступ, идемпотентно).
- **Права**: `DELETE`/`PUT` от того же токена работают штатно; обновления
  (`task_update`) делаются merge-ом: GET текущего тела → наложение патча → POST
  полным телом (частичный PATCH не поддержан).
- **Rename bucket** через `PUT /buckets/{id}` → 405 в этой версии; переименование
  не используется.

Observability: каждый вызов инструмента пишет JSON-лог в stderr
(`{"msg":"tool call","tool":...,"duration_ms":...,"status":"ok|error"}`), при
завершении — сводка `tool stats` по каждому инструменту. По логам видно, какой
инструмент тормозит или падает, без отладчика.

## Dev-стенд (docker compose)

Полный стек «Очереди 2» поднимается одной командой (`docker-compose.dev.yml`,
карточка #52): Vikunja на Postgres, ParadeDB (BM25 `search_history`),
Qdrant и Ollama (bge-m3). Порты намеренно в верхних диапазонах, чтобы не
конфликтовать с боевыми инстансами:

| Сервис   | Адрес                        | Примечание                              |
|----------|------------------------------|-----------------------------------------|
| Vikunja  | http://localhost:13457       | Postgres backend, registration выключена |
| Qdrant   | http://localhost:16333       | UI: `/dashboard`                        |
| ParadeDB | localhost:15433              | postgres `viktor/viktor`, БД `viktor`   |
| Ollama   | http://localhost:11435       | `bge-m3` тянется отдельно (см. ниже)    |

```sh
make dev-up          # поднять весь стек
make dev-down        # остановить (данные в named volumes)
make dev-logs        # хвост логов
make dev-reset       # снести вместе с данными
```

Первый запуск:

```sh
# админ Vikunja:
docker compose -f docker-compose.dev.yml exec vikunja \
  /app/vikunja user create --user admin --password <pass> --email admin@local
# модель эмбеддингов:
docker compose -f docker-compose.dev.yml exec ollama ollama pull bge-m3
```

`search_history` и BM25-индекс создаются автоматически при первом старте
ParadeDB (`deploy/paradedb-init/01_search_history.sql`); Go-стор держит
свою идемпотентную миграцию (card #867). Корпус истории наполняется
`viktor history sync` (dev-блок в `.env.example`). Для `memory sync`
против стенда см. dev-блок в `.env.example`.

## Выбор SDK

Официальный [modelcontextprotocol/go-sdk](https://github.com/modelcontextprotocol/go-sdk) (v1.8.0) — см. [ADR 0001](docs/adr/0001-sdk-choice.md).

Апстрим: hard fork от vikunja-mcp 0.9.3 (PyPI) с письменной политикой
расхождений и чеклистом сверки — см. [ADR 0002](docs/adr/0002-hard-fork-policy.md).

## Статус

Актуальный релиз: **v0.9.3** (Go, 116 tools, unit + golden + surface-check +
live-тесты против реального Vikunja v2.7.1 и Qdrant; macOS + Linux +
Windows — CI-джобы и релизные артефакты для всех трёх ОС).

Пройдено и в бою: полный перенос апстрима; multi-instance; shadow-offline;
FSM-жизненный цикл с верификацией диффов; семантическая память (hybrid,
repo-scoped, doctor/full-rescan/ghost-свит); BM25-история (ParadeDB) и
`syncd`; детерминированный скоринг дня с defer-таксономией, эскалацией и
непрерывными целями (goals-маркер); журнал рефлексии в PostgreSQL;
семантический MMU сессий — страницы/tiers, fault-детекция, working set,
prefetch по графу задач, two-stage поиск с экспериментально
подтверждённой точностью (docs/SEMANTIC-MMU-RESULTS.md); эпическая
траектория — baseline/якоря, `trajectory_check`, step-вердикты,
дрейф-журнал с дедупом, калибровка порогов (0.55) и MMU-замыкание
(ADR 0006, карточки #1693–#1699). Ближайшие шаги — bot-идентичность
агентов (card #616, ждёт апгрейда инстанса) и живой A/B политик
замещения по `hit_rate_contribution` из рабочих сессий.

## Лицензия

[MIT](LICENSE)
