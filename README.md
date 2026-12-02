# GitHub Monitor Telegram

Бот на Go проверяет ветки и pull request в GitHub через REST API и отправляет уведомления в личный чат владельцу. Telegram подключается через long polling. Для запуска нужны исходящие HTTPS-соединения с `api.github.com` и `api.telegram.org`.

## Запуск

1. Создай бота в [@BotFather](https://t.me/BotFather) и скопируй его токен.
2. Скачай архив для своей системы из раздела **Actions → Build binaries → Artifacts** и распакуй его. Для сборки из исходников используй Go 1.26 и `go build -o github-monitor-telegram .` (`go build -o github-monitor-telegram.exe .` в Windows).
3. Скопируй `.env.example` в `.env` в каталоге бинарника и заполни файл.

   ```dotenv
   TELEGRAM_BOT_TOKEN=123456789:token_from_botfather
   TELEGRAM_OWNER_ID=123456789
   GITHUB_TOKEN=
   ```

   `TELEGRAM_OWNER_ID` — числовой ID твоего пользователя Telegram. С пустым `GITHUB_TOKEN` бот отслеживает публичные репозитории. Для приватных репозиториев добавь токен с доступом к нужным репозиториям и правами `Contents: Read` и, для уведомлений о PR, `Pull requests: Read`. [Права для веток](https://docs.github.com/en/rest/branches/branches#list-branches), [права для PR](https://docs.github.com/en/rest/pulls/pulls#list-pull-requests).

4. Запусти `./github-monitor-telegram` или `.\github-monitor-telegram.exe` в Windows и отправь боту `/start` в личном чате. Используй один запущенный экземпляр для этого токена. Если у бота ранее был настроен webhook, отключи его перед запуском. [Документация по long polling](https://core.telegram.org/bots/api#getupdates).

## Команды владельца

| Команда | Действие |
| --- | --- |
| `/start`, `/help` | Показать справку |
| `/add owner/repo` | Добавить репозиторий. Также принимает `https://github.com/owner/repo` |
| `/list` | Показать настройки отслеживания |
| `/branches owner/repo main release/v2` | Отслеживать указанные ветки. Названия чувствительны к регистру |
| `/branches owner/repo *` | Отслеживать все ветки, включая новые |
| `/pr owner/repo on`, `/pr owner/repo off` | Включить или выключить уведомления о PR |
| `/interval owner/repo 10m` | Задать интервал для репозитория. Поддерживаются `1m30s`, `2h` и другие длительности Go с точностью до секунды. Минимум `1m` |
| `/remove owner/repo` | Удалить репозиторий из списка |

У нового репозитория включены все ветки и уведомления о PR, интервал — `10m`. Первая успешная проверка запоминает текущее состояние. После неё бот сообщает о создании и удалении веток, изменении SHA их HEAD, а также о создании, закрытии и слиянии PR. При выборе веток PR фильтруются по целевой ветке. Проверки видят состояние на момент опроса. Несколько изменений одной ветки между проверками отображаются как одно изменение SHA.

Бот создаёт `repositories.json` рядом с бинарником. В файле хранятся настройки, время следующей проверки, ETag и ожидающие отправки уведомления. Для переноса бота останови его и перенеси `.env` и `repositories.json` вместе с бинарником.

У каждой страницы GitHub API свой ETag. Бот отправляет его в `If-None-Match` и при `304 Not Modified` использует сохранённую страницу. Без токена GitHub обычно разрешает 60 запросов в час с IP-адреса. С токеном авторизованный запрос с ответом `304` не расходует основной лимит. При достижении лимита проверки откладываются до указанного GitHub времени. [Условные запросы](https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api#use-conditional-requests), [лимиты GitHub](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api).

## Сборка в GitHub Actions

Workflow `Build binaries` запускается по `push`, `pull_request` и вручную. После тестов он сохраняет архивы с бинарниками, `.env.example` и этой инструкцией.

| Система | Архитектуры |
| --- | --- |
| Linux | x86-64, ARM64, ARMv7 |
| macOS | Intel, Apple Silicon |
| Windows | x86-64, ARM64 |
