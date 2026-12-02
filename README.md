# GitHub Monitor Telegram

Бот на Go отслеживает коммиты в ветках, pull request, публикации релизов и результаты GitHub Actions через REST API. Уведомления приходят в личный чат владельца. Telegram подключается через long polling. Для запуска нужны исходящие HTTPS-соединения с `api.github.com` и `api.telegram.org`.

## Запуск

1. Создай бота в [@BotFather](https://t.me/BotFather) и скопируй его токен.
2. Скачай архив для своей системы из раздела **Actions → Build binaries → Artifacts** и распакуй его. Для сборки из исходников используй Go 1.26 и `go build -o github-monitor-telegram .` (`go build -o github-monitor-telegram.exe .` в Windows).
3. Скопируй `.env.example` в `.env` в каталоге бинарника и заполни файл.

   ```dotenv
   TELEGRAM_BOT_TOKEN=123456789:token_from_botfather
   TELEGRAM_OWNER_ID=123456789
   GITHUB_TOKEN=
   ```

   `TELEGRAM_OWNER_ID` — числовой ID твоего пользователя Telegram. С пустым `GITHUB_TOKEN` бот отслеживает публичные репозитории. Для приватных репозиториев добавь токен с доступом к нужным репозиториям и правами `Contents: Read` для веток, коммитов и релизов, `Pull requests: Read` для PR и `Actions: Read` для GitHub Actions. [Права для веток](https://docs.github.com/en/rest/branches/branches#list-branches), [права для PR](https://docs.github.com/en/rest/pulls/pulls#list-pull-requests), [права для Actions](https://docs.github.com/en/rest/actions/workflow-runs#list-workflow-runs-for-a-repository).

4. Запусти `./github-monitor-telegram` или `.\github-monitor-telegram.exe` в Windows и отправь боту `/start` в личном чате. Используй один запущенный экземпляр для этого токена. Если у бота ранее был настроен webhook, отключи его перед запуском. [Документация по long polling](https://core.telegram.org/bots/api#getupdates).

## Меню владельца

Отправь `/start` или `/menu` в личном чате. Нажми **Добавить репозиторий** и отправь `owner/repo` или ссылку на GitHub. Нажми на название добавленного репозитория, чтобы открыть его настройки.

- **Ветки**. Включи отслеживание всех веток или отметь нужные в списке и нажми **Сохранить**. Кнопка **Ввести названия** позволяет указать ветки вручную, в том числе те, которые ещё не появились в GitHub.
- **Включить PR** или **Выключить PR**. Переключи уведомления о pull request.
- **Включить релизы** или **Выключить релизы**. Переключи уведомления о публикации релизов и предрелизов.
- **Включить Actions** или **Выключить Actions**. Переключи уведомления о результатах GitHub Actions.
- **Интервал**. Выбери готовое значение или введи своё, например `1m30s`.
- **Удалить**. Подтверди удаление репозитория из списка отслеживания.

## Текстовые команды

Любую настройку можно изменить командой в том же личном чате.

| Команда | Действие |
| --- | --- |
| `/start`, `/menu` | Открыть меню |
| `/help` | Показать справку |
| `/add owner/repo` | Добавить репозиторий. Также принимает `https://github.com/owner/repo` |
| `/list` | Показать настройки отслеживания |
| `/branches owner/repo main release/v2` | Отслеживать указанные ветки. Названия чувствительны к регистру |
| `/branches owner/repo *` | Отслеживать все ветки, включая новые |
| `/pr owner/repo on`, `/pr owner/repo off` | Включить или выключить уведомления о PR |
| `/releases owner/repo on`, `/releases owner/repo off` | Включить или выключить уведомления о релизах |
| `/actions owner/repo on`, `/actions owner/repo off` | Включить или выключить уведомления о GitHub Actions |
| `/interval owner/repo 10m` | Задать интервал для репозитория. Поддерживаются `1m30s`, `2h` и другие длительности Go с точностью до секунды. Минимум `1m` |
| `/remove owner/repo` | Удалить репозиторий из списка |
| `/cancel` | Отменить ввод и вернуться к списку |

У нового репозитория включены все ветки и уведомления о PR, интервал — `10m`. Уведомления о релизах и Actions включаются отдельно для каждого репозитория. Первая успешная проверка каждого типа запоминает текущее состояние.

- При изменении SHA ветки бот запрашивает `GET /repos/{owner}/{repo}/compare/{old_sha}...{new_sha}` и собирает все страницы сравнения. Все коммиты попадают в одно уведомление с коротким SHA, заголовком и именем автора, если GitHub его вернул. Если список превышает лимит текста Telegram, бот отправляет весь список файлом `commits.txt` в одном сообщении. [GitHub Compare](https://docs.github.com/en/rest/commits/commits#compare-two-commits), [лимит текста в Telegram](https://core.telegram.org/bots/api#sendmessage).
- Уведомления по PR приходят при создании, закрытии и слиянии. При выборе веток PR фильтруются по целевой ветке.
- Релизы и Actions отслеживаются по всему репозиторию. Уведомления приходят о публикациях релизов и предрелизов и о завершении запусков с итогом GitHub Actions. Бот продолжает проверять уже замеченные незавершённые запуски по ID, даже если они ушли из списка новых. Быстрые перезапуски старых workflow могут пройти между проверками вне списка недавно созданных запусков.

Бот создаёт `repositories.json` рядом с бинарником. В файле хранятся настройки, время следующей проверки, ETag и ожидающие отправки уведомления. Для переноса бота останови его и перенеси `.env` и `repositories.json` вместе с бинарником.

У каждой страницы GitHub API свой ETag. Бот отправляет его в `If-None-Match` и при `304 Not Modified` использует сохранённую страницу. Без токена GitHub обычно разрешает 60 запросов в час с IP-адреса. С токеном авторизованный запрос с ответом `304` не расходует основной лимит. При достижении лимита проверки откладываются до указанного GitHub времени. [Условные запросы](https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api#use-conditional-requests), [лимиты GitHub](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api).

## Сборка в GitHub Actions

Workflow `Build binaries` запускается по `push`, `pull_request` и вручную. После тестов он сохраняет архивы с бинарниками, `.env.example` и этой инструкцией.

| Система | Архитектуры |
| --- | --- |
| Linux | x86-64, ARM64, ARMv7 |
| macOS | Intel, Apple Silicon |
| Windows | x86-64, ARM64 |
