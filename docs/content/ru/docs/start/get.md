+++
title = "Получить VRCVH"
description = "Выберите сборку или соберите программу со встроенным адаптером."
weight = 10
+++

Сначала откройте [GitHub Releases](https://github.com/x3ps/vrcvh/releases). Если в выпуске есть подходящий файл, скачайте его с учётом ОС и архитектуры процессора. Для Proton нужна версия под Linux: она сама установит встроенный адаптер для Windows. Для Windows выберите сборку x64.

Для x64 выберите `amd64`, для Apple Silicon и Linux ARM64 — `arm64`. Перед распаковкой сравните SHA-256 архива со строкой в `SHA256SUMS` из того же выпуска. В архиве только `vrcvh` (Linux и macOS) или `vrcvh.exe` (Windows), без медиапрограмм для сервера.

## AppImage для Linux с серверными инструментами

Для систем с glibc, например Ubuntu 22.04+, Debian 12+ или Fedora, выберите `vrcvh_<тег>_linux_<архитектура>.AppImage`. В него входят CLI, FFmpeg, ffprobe, yt-dlp, EJS и Deno. Сравните SHA-256 файла со строкой в `SHA256SUMS` этого выпуска, затем переименуйте файл в `vrcvh.AppImage`. Устанавливать Nix не нужно.

```sh
chmod +x vrcvh.AppImage
./vrcvh.AppImage version
```

Без FUSE для каждого запуска используйте отдельный приватный временный каталог:

```sh
(
  tmp=$(mktemp -d) || exit 1
  trap 'rm -rf "$tmp"' EXIT
  TMPDIR="$tmp" ./vrcvh.AppImage --appimage-extract-and-run version
)
```

Для systemd один раз распакуйте образ в **новый приватный постоянный каталог**. Сохраните весь `squashfs-root`, включая `usr/bin/tools`. В дальнейших командах вместо `vrcvh` указывайте `squashfs-root/AppRun`. После настройки сервера установите пользовательскую службу с абсолютным путём к конфигурации:

```sh
image="$PWD/vrcvh.AppImage"
mkdir -m 700 "$HOME/vrcvh-app" &&
  cd "$HOME/vrcvh-app" &&
  "$image" --appimage-extract &&
  squashfs-root/AppRun service install --user \
    --config "$HOME/.config/vrcvh/config.toml"
```

## Если подходящей сборки нет

На Linux или macOS установите Nix и включите `flakes` и `nix-command`. В корне [проекта](https://github.com/x3ps/vrcvh) выберите одну из команд. Для первой сборки нужен интернет.

```bash
nix develop --no-update-lock-file . -c make build
```

Получится `bin/vrcvh` для системы, где вы запустили сборку. Чтобы вместо этого получить `bin/vrcvh.exe` для Windows x64:

```bash
nix develop --no-update-lock-file . -c make windows
```

Если вы распаковали архив исходников, замените `.` на `path:.`. Оставьте данные сервера, личные файлы и секреты за пределами проекта: даже игнорируемые файлы могут попасть в хранилище Nix.

## Проверка программы

Поместите программу в доверенный каталог из `PATH`. Откройте новый терминал:

```sh
vrcvh version
```

Должен появиться номер версии. Если команда не найдена, запустите `./vrcvh version` или `.\vrcvh.exe version` из каталога программы и исправьте `PATH`. Если ОС не может запустить файл, проверьте архитектуру.

Адаптер уже встроен. Для [подключения к серверу]({{< relref "/docs/start/vrchat" >}}) достаточно клиента. Для [своего сервера]({{< relref "/docs/start/server" >}}) понадобятся ещё и инструменты для работы с видео.
