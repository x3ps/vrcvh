---
title: "Linux: systemd"
description: "Запускайте VRCVH при входе или загрузке системы, передавайте токен через закрытый файл и обновляйте сервер без потери библиотеки."
weight: 10
---

Выберите **один** вариант. Пользовательская служба запускается вместе с диспетчером служб пользователя, обычно при входе. Системная стартует при загрузке от отдельной учётной записи. Не занимайте один порт или каталог данных двумя процессами.

Сначала [запустите сервер вручную]({{< relref "/docs/start/server" >}}), затем остановите его сочетанием Ctrl+C. Примеры для Bash рассчитаны на проверенный файл `./vrcvh` и новые каталоги вне исходников. Установите проверенные инструменты в PATH службы или задайте абсолютные пути в `[tools]`. Псевдонимы команд и временное окружение Nix службе не помогут.

## При входе: служба пользователя

Работайте под обычной учётной записью, без sudo. Указывайте `--user` при каждом обращении к службе. Если вы уже проверили эти же файлы под этой же учётной записью, пропустите их создание.

```bash
umask 077
app="$HOME/.local/bin/vrcvh"
dir="$HOME/.config/vrcvh"
mkdir -p "$HOME/.local/bin" "$dir"
install -m 755 ./vrcvh "$app"
"$app" init --config "$dir/config.toml"
```

Возьмите токен из менеджера паролей (32 случайных байта, 64 шестнадцатеричные цифры). Ввод скрыт, трассировка команд отключена. Команды создадут файл, доступный только владельцу, и не перезапишут существующий.

```bash
set +x
(
  set -eC
  read -rsp 'VRCVH_TOKEN: ' token; echo
  [[ $token =~ ^[[:xdigit:]]{64}$ ]]
  printf 'VRCVH_TOKEN=%s\n' "$token" > "$dir/token.env"
  VRCVH_TOKEN="$token" "$app" doctor --config "$dir/config.toml"
)
```

Устраните все `FAIL`, прежде чем продолжать. Служба всегда читает `%h/.config/vrcvh/token.env`, даже если вы изменили путь к TOML или `XDG_CONFIG_HOME`. Относительные пути к данным отсчитываются от каталога TOML.

```bash
"$app" service --user install --config "$dir/config.toml"
"$app" service --user start
"$app" service --user status
```

## При загрузке: системная служба

Это **альтернатива** пользовательской службе. Здесь утилита Linux `useradd` создаёт непривилегированного пользователя, отдельную группу и домашний каталог с правом записи. Пропустите создание учётной записи, если она уже есть. Служба не должна иметь права менять исполняемый файл и TOML.

```bash
sudo useradd --system --user-group --create-home --home-dir /var/lib/vrcvh --shell /usr/sbin/nologin vrcvh
sudo install -m 755 ./vrcvh /usr/local/bin/vrcvh
sudo install -d -m 750 -o root -g vrcvh /etc/vrcvh
sudo /usr/local/bin/vrcvh init --config /etc/vrcvh/config.toml
sudo chown root:vrcvh /etc/vrcvh/config.toml
sudo chmod 640 /etc/vrcvh/config.toml
```

Откройте `/etc/vrcvh/config.toml` от имени root. Замените существующий раздел `[storage]`: из-за `ProtectSystem=full` служба не может писать в `/etc`, а `PrivateTmp=yes` изолирует временные файлы.

```toml
[storage]
data = "/var/lib/vrcvh/data"
cache = "/var/lib/vrcvh/cache"
temp = "/var/lib/vrcvh/temp"
key_file = "/var/lib/vrcvh/secrets/master.key"
```

При отключённой трассировке введите тот же токен из 64 шестнадцатеричных цифр. Системный диспетчер читает `/etc/vrcvh/token.env` от имени root, а не от имени службы. До установки выполните диагностику с этим файлом от имени пользователя службы.

```bash
sudo bash -eC -c '
  umask 077
  read -rsp "VRCVH_TOKEN: " token; echo
  [[ $token =~ ^[[:xdigit:]]{64}$ ]]
  printf "VRCVH_TOKEN=%s\n" "$token" > /etc/vrcvh/token.env
'
sudo systemd-run --wait --pipe --collect --uid=vrcvh \
  -p EnvironmentFile=/etc/vrcvh/token.env \
  /usr/local/bin/vrcvh doctor --config /etc/vrcvh/config.toml
```

Если диагностика прошла успешно:

```bash
sudo /usr/local/bin/vrcvh service install --config /etc/vrcvh/config.toml
sudo /usr/local/bin/vrcvh service start
sudo /usr/local/bin/vrcvh service status
```

## Проверка и управление

`install` регистрирует запущенный исполняемый файл с **абсолютным** путём к TOML и включает автозапуск `vrcvh.service`. Команда не записывает токен, не запускает сервер и не перезаписывает существующую службу. После запуска дождитесь `active` и проверьте сам сервер:

```bash
curl -fsS http://127.0.0.1:17654/healthz
```

Ожидаемый ответ — `ready`. При ошибке посмотрите `journalctl --user -u vrcvh.service -n 50` или `sudo journalctl -u vrcvh.service -n 50`. Проверьте обязательный файл окружения, владельцев каталогов и пути к инструментам. Перед повторным `doctor` остановите службу: диагностика пробует занять порт.

| Действие | Пользовательская | Системная |
|---|---|---|
| Применить изменения TOML или токена | `"$app" service --user restart` | `sudo /usr/local/bin/vrcvh service restart` |
| Остановить | `"$app" service --user stop` | `sudo /usr/local/bin/vrcvh service stop` |
| Удалить | `"$app" service --user uninstall` | `sudo /usr/local/bin/vrcvh service uninstall` |

## Обновление и откат

Остановите сервер, [сделайте резервную копию]({{< relref "/docs/guides/privacy" >}}) и сохраните старый исполняемый файл. Отдельно защитите копию соответствующего главного ключа. Замените только программу по прежнему пути командой `install -m 755` из выбранного варианта. Повторите диагностику, запуск и проверку готовности. Для отката остановите службу и верните прежнюю программу, настройки, данные и ключ из копии до обновления. Не открывайте новую базу старой версией. Для смены пути к программе или TOML удалите регистрацию и установите службу заново.

`uninstall` останавливает службу, отключает автозапуск и удаляет только созданный VRCVH файл службы. Учётная запись, программа, настройки, файл токена и данные остаются. Сохраняйте защиту файлов и после удаления. Для удалённых игроков [настройте HTTPS]({{< relref "/docs/deploy/https" >}}).
