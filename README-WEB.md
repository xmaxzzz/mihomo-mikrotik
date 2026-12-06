# mihomo-mikrotik + веб-панель серверов

Форк [wiktorbgu/mihomo-mikrotik](https://github.com/wiktorbgu/mihomo-mikrotik) с веб-управлением серверами:
**VLESS, Hysteria2, Mieru, Naive** (плюс любые ссылки, которые понимает mihomo: vmess, trojan, ss, tuic, anytls).
Всё остальное (SUB/SRV/AWG, tproxy/tun, шаблон конфига) работает как в оригинале.

## Как устроено

```
браузер ──► mihomo-web :8080 ──► /etc/mihomo/web/servers.json   (источник правды)
                │                └─► servers.txt (base64 uri-list) ──► file-провайдер WEB в mihomo
                │                                                       (PUT /providers/proxies/WEB, без рестарта)
                └─► naive (по процессу на сервер) socks5 127.0.0.1:20800+ ──► в mihomo как socks5
```

Провайдер `WEB` подключается первым в группы `AUTO / FALLBACK / MANUAL / LOADBALANCE`.
Нет ни одного включённого сервера → direct-заглушка «Нет серверов (напрямую)» (как в исходном образе).

## Переменные окружения

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `WEB_ENABLE` | `true` | включить панель и провайдер WEB |
| `WEB_PORT` | `8080` | порт панели |
| `WEB_USER` | `admin` | логин Basic auth |
| `WEB_PASSWORD` | = `UI_SECRET` | пароль; если оба пусты — панель **без пароля** (предупреждение в логе) |
| `NAIVE_BASE_PORT` | `20800` | первый локальный порт для naive |
| `NAIVE_UID` | `2080` | uid процессов naive; в TUN-режиме исключается из auto-route. **Не ставить 0**: naive зациклится через TUN |
| `NAIVE_DNS` | пусто | DNS для резолва адреса naive-сервера мимо системного (если в контейнере fake-ip DNS) |
| `NAIVE_MAX` | `2` | пул naive: сколько naive-серверов держать запущенными одновременно (каждый процесс ~20–30 МБ). `0` — запускать все (как раньше) |
| `NAIVE_PROBE_INTERVAL` | `10m` | как часто проверять резервные naive (по одному, коротким запуском на служебном порту) |
| `NAIVE_ACTIVE_CHECK` | `60s` | как часто проверять запущенные naive через их порт; упавший заменяется лучшим из резерва |
| `NAIVE_PROBE_PORT` | `NAIVE_BASE_PORT-1` | служебный порт для проверки резерва |
| `HEALTH_CHECK_URL` / `HEALTH_CHECK_TIMEOUT` | из образа | для кнопок «Проверить» |
| `WEB_MONITOR_INTERVAL` | `5` | опрос соединений mihomo, секунд; `0` — монитор выключен |
| `WEB_LOG_STATUS` | `300` | раз в сколько секунд писать в журнал (RouterOS) строку `status: via=… conns=… rate …`; `0` — не писать |
| `WEB_LOG_CONNECTIONS` | `false` | писать в журнал каждое новое соединение (`conn TCP 192.168.x.x -> host:443 via DE`) — для отладки, шумно |
| `WEB_LOG_STREAM_LEVEL` | `info` | уровень журнала mihomo для веба/консоли (`debug/info/warning/error/off`); не зависит от `LOG_LEVEL` |
| `WEB_SOCKET` | `/run/mihomo-web.sock` | unix-сокет для консоли; `off` — выключить |
| `WEB_SUB_INTERVAL` | `12` | обновление подписок, часов, если подписка не прислала `Profile-Update-Interval` |

## Подписки

В «Добавить сервер» (веб) или `a` (консоль) можно вставить ссылку подписки `https://…`
(формат v2rayN / Shadowrocket: base64 или текстом список ссылок; так отдаёт, например, панель RIXXX `/sub/<токен>`).

- Панель скачивает список и раскладывает его на отдельные серверы (в списке — с отступом под подпиской).
  naive из подписки поднимается своим процессом, как обычный naive. Неизвестные схемы (`tt://` и т.п.) пропускаются,
  их число видно в строке подписки.
- Серверы подписки хранятся в `servers.json` и переживают перезагрузку без интернета.
- Обновление: само по интервалу из заголовка подписки `Profile-Update-Interval` (иначе `WEB_SUB_INTERVAL`),
  после ошибки — повтор через 30 минут, старый набор при этом остаётся. Вручную — «Обновить» в вебе,
  `p N` в меню, `vpn refresh [N]`. Тот же сервер (та же ссылка) сохраняет имя и порт naive.
- Скачивание: напрямую, при неудаче — через mixed-порт mihomo (`MIXED_PORT`, т.е. через VPN).
- Серверы подписки можно выбирать и проверять; менять, выключать и удалять — только подписку целиком.
- JSON (sing-box) и Clash YAML не поддерживаются — ссылка должна отдавать список ссылок
  (у RIXXX — без `?client=karing` / `?format=singbox`).

## Мониторинг

- **Веб**, блок «Активность»: скорость приёма/отдачи, число соединений по серверам, график за 15 минут,
  последние запросы (клиент → сайт → через какой сервер), события. Кнопки «Соединения» (текущие, с фильтром)
  и «Журнал mihomo» (каждый запрос на уровне info, вживую).
  `напрямую` (жёлтым) у соединения из TUN — признак утечки мимо VPN.
- **Журнал RouterOS** (`/log print where topics~"container"`): `route: via DE …` при старте,
  `route changed: DE -> N1`, `server DE DOWN` / `UP`, и раз в `WEB_LOG_STATUS` секунд
  `status: via=DE alive=yes delay=85ms conns=12 rate down=1.2Mbit/s up=… | last 5m0s: new=340 … top=youtube.com:120,…`.
  Строки на ASCII — RouterOS не ломает их кодировку.

## Консоль (RouterOS / SSH)

Внутри контейнера команда `vpn` (обёртка над `mihomo-web menu`) — то же управление, что в вебе.
Связь с панелью через unix-сокет, пароль не нужен (доступ есть только у root внутри контейнера).

```routeros
/container shell [find name=mihomo-mikrotik]
```
```sh
vpn            # интерактивное меню: список, u N — использовать, c N — проверить, m — режим, a — добавить,
               # w — монитор вживую, s — соединения, j/f — журнал mihomo, ? — все команды
vpn status     # разовые команды
vpn list
vpn use 2      # или по имени: vpn use DE
vpn mode auto  # auto | fallback | manual | balance | direct
vpn test       # проверить все; vpn test 2 — один
vpn conns youtube
vpn logs -f youtube
```

Терминал RouterOS (WinBox, SSH на роутер) выбрасывает всё, что не ASCII, поэтому по умолчанию консоль
на английском (`Traffic via: DE`, значки `* -> down up`); русские имена серверов — транслитом.
В нормальном терминале (SSH из Windows Terminal, `docker exec`) — `vpn --ru` (`--utf8`) или `VPN_UTF8=1`;
при `LANG=*.UTF-8` русский включается сам. `vpn --en` — английский принудительно.

## Утечки UDP мимо VPN

Naive (и SOCKS5 без UDP) передаёт только TCP. Для UDP mihomo пропускает правило `IN-NAME,tun-in,SELECTOR`,
и раньше такой трафик падал в `MATCH,GLOBAL` (= DIRECT) — QUIC и звонки к сайтам из списка шли через WAN мимо VPN.
Шаблон закрывает это так:

```yaml
  - IN-NAME,tun-in,SELECTOR                       # TCP и UDP, если выбранный сервер умеет UDP
  - AND,((IN-NAME,tun-in),(NETWORK,udp)),UDP      # иначе UDP — через группу UDP
  - IN-NAME,tun-in,REJECT                         # всё прочее из списка — блок, не DIRECT
```

Группа `UDP` — url-test: `REJECT` + все провайдеры без `Socks5|Http|Direct`. Выбирается самый быстрый
живой сервер с UDP (Hysteria2, VLESS, …); если живых нет — первый в группе, `REJECT`.
Итог: при naive TCP идёт через naive, QUIC и звонки — через, например, Hysteria2 из `SRV1`;
нет ни одного UDP-сервера — UDP блокируется (браузер откатывается на TCP), но мимо VPN не уходит.

Своя (не шаблонная) конфигурация (`CONFIG=...` без шаблона): провайдер WEB добавьте вручную:

```yaml
proxy-providers:
  WEB:
    type: file
    path: /etc/mihomo/web/servers.txt
    health-check: { enable: true, url: https://www.gstatic.com/generate_204, interval: 300, lazy: true }
```

## Форматы ссылок

```
vless://UUID@host:443?encryption=none&security=reality&sni=www.microsoft.com&fp=chrome&pbk=KEY&sid=ID&flow=xtls-rprx-vision&type=tcp#Имя
hy2://PASSWORD@host:443,20000-30000/?sni=host&obfs=salamander&obfs-password=X#Имя
mierus://USER:PASS@host?handshake-mode=HANDSHAKE_NO_WAIT&multiplexing=MULTIPLEXING_LOW&port=2012&protocol=TCP&profile=default#Имя
naive+https://USER:PASS@host:443?insecure-concurrency=2#Имя
naive+quic://USER:PASS@host:443#Имя
```

Mieru-ссылка с несколькими `port`/`protocol` даёт несколько прокси `Имя:порт/протокол`.
Naive — только TCP (UDP/QUIC-трафик клиентов через naive не идёт; правило `QUIC UDP 443` в шаблоне на это и рассчитано).

## Сборка

GitHub Actions (`.github/workflows/build-web.yml`) на каждый push в `master`:
- `xmaxzzz/mihomo-mikrotik:latest` и `:<sha7>` на Docker Hub для `arm/v7, arm64, amd64`
  (`provenance: false` — иначе RouterOS не тянет);
- бинари сжаты UPX (`WITH_UPX=1`): mihomo ~56→13 МБ, naive ~10.5→3.8 МБ, панель 5.7→1.6 МБ —
  образ помещается во внутреннюю NAND 128 МБ (L009);
- артефакт `mihomo-mikrotik-armv7.tar` — установка файлом.

Секреты репозитория: `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN` (Docker Hub PAT, Read & Write).

Локально:
```bash
docker buildx build --platform linux/arm/v7 --build-arg WITH_UPX=1 -t xmaxzzz/mihomo-mikrotik:test --load .
```

## Развёртывание

L009 во внутреннюю память — **[DEPLOY-L009.md](DEPLOY-L009.md)**.


## Пул naive

Каждый процесс naive — сетевой стек Chromium (~20–30 МБ). Подписка с 9 naive-серверами раньше давала 9 процессов и
на L009 (512 МБ, `memory-high` контейнера 200 МБ) контейнер убивался по памяти. Теперь одновременно запущены
только `NAIVE_MAX` naive-серверов:

- **закреплённый** — выбран вручную («Использовать» / `u N`): запускается сразу (2–5 с) и держится, пока режим `MANUAL`;
- **активные** — остальные места, лучшие по последней проверке задержки; в mihomo живые, участвуют в `AUTO`/`FALLBACK`;
- **резерв** — процесса нет; раз в `NAIVE_PROBE_INTERVAL` каждый коротко поднимается на служебном порту и
  проверяется запросом `HEALTH_CHECK_URL`, задержка видна в панели и консоли (`○ … резерв (проверен N мин назад)`).

Раз в `NAIVE_ACTIVE_CHECK` запущенные проверяются через их порт; упавший заменяется лучшим из резерва (с гистерезисом,
чтобы не дёргать рабочий процесс из-за мелкой разницы). «Проверить» на резервном — внеочередная проверка,
«Проверить всё» — проверка всего резерва в фоне. Процессов naive не больше `NAIVE_MAX + 1` (активные и одна проверка).
