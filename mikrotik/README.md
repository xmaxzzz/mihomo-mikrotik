# Установка и обновление на MikroTik одной командой

RouterOS 7.20+. Скрипт ставит/обновляет контейнер(ы) `xmaxzzz/mihomo-mikrotik` (веб-панель, консоль `vpn`, подписки).

## Одна команда (терминал RouterOS)

```
/file remove [find name=mihomo-install.rsc]; :do {/tool fetch url="https://raw.githubusercontent.com/xmaxzzz/mihomo-mikrotik/master/mikrotik/install.rsc" dst-path=mihomo-install.rsc} on-error={/tool fetch url="https://cdn.jsdelivr.net/gh/xmaxzzz/mihomo-mikrotik@master/mikrotik/install.rsc" dst-path=mihomo-install.rsc}; :delay 2s; /import mihomo-install.rsc
```

Что делает `install.rsc`:
1. ставит (или перезаписывает) скрипты `mihomo-update` и `mihomo-uae-routing`;
2. запускает `mihomo-update` — 2–5 минут на контейнер, ход в терминале и в логе.

Повторный запуск той же команды = обновление скриптов и контейнера. Только контейнер, без перекачки скриптов: `/system script run mihomo-update`.

## Что делает `mihomo-update`

- находит контейнер по veth (`MIHOMO`, второй — `veth-uae`) и сохраняет **его** `name`, `envlists`, `mountlists`, `root-dir`, `dns`; меняется только образ (`:latest`);
- убирает env `CONFIG` (свой конфиг) → шаблон образа, где в `SELECTOR` есть `MANUAL` (иначе `u N` / «Использовать» падают с `PUT /proxies/SELECTOR: 400 ... proxy not exist`);
- сбрасывает `entrypoint` (обёртки `entrypoint-wrapper.sh` не нужны: naive/mieru встроены); предупреждает об env `SRV…` на `127.0.0.1:1088/1089`;
- на время замены выключает mangle `comment=mihomo` / nat `comment=mihomo-dns`, включает после `running`;
- пробрасывает веб на адрес роутера из LAN: основной `:8080`, UAE `:8081` (правила `comment~"^mihomo-web-nat"`);
- проверяет через API mihomo, что в `SELECTOR` есть `MANUAL`.

Второй контейнер UAE (`veth-uae`) обрабатывается автоматически, только если на роутере есть veth и контейнер или envlist `MIHOMO_UAE`.
Маршрут UAE (DNS static `comment=UAE` → `za_dpi_UAE` → `dpi_mark_uae` → 192.168.254.12) ставит `/system script run mihomo-uae-routing` — запускать вручную, один раз.

## Проверка

```
/log print where message~"mihomo-update: (OK|WARN|ERROR)"
```

Нужно: `OK: ... running`, `OK: SELECTOR has MANUAL`. Панель: `http://<IP роутера>:8080/` (логин `admin`, пароль `WEB_PASSWORD`).

## Перед первым запуском

```
/system backup save name=pre-mihomo
/container print detail
```

Откат: `/system backup load name=pre-mihomo` (перезагрузка).

Правки настроек в скрипте на роутере (тег образа, `insts`) перезаписываются при повторной установке — менять в `install.rsc` здесь.
