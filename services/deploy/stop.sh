#!/bin/bash
# Остановка systemd-служб cbrmedia на сервере (Ubuntu).
#
#   services/deploy/stop.sh                 все службы: recorder tbot api converter
#   services/deploy/stop.sh recorder api    только перечисленные
#
# Автозапуск не трогает: после перезагрузки сервера службы запустятся снова.
# Чтобы не запускались — services/deploy/disable.sh. Запустить обратно:
# sudo systemctl start cbr-<служба> или services/deploy/install.sh.

set -u

ALL_SERVICES=(recorder tbot api converter)

die() { echo "❌ $*" >&2; exit 1; }

if [ $# -eq 0 ]; then
  SERVICES=("${ALL_SERVICES[@]}")
else
  SERVICES=("$@")
  for svc in "${SERVICES[@]}"; do
    [[ " ${ALL_SERVICES[*]} " == *" $svc "* ]] || die "неизвестная служба: $svc (есть: ${ALL_SERVICES[*]})"
  done
fi

command -v systemctl >/dev/null 2>&1 || die "systemctl не найден: скрипт для сервера с systemd"

FAILED=()
for svc in "${SERVICES[@]}"; do
  unit="cbr-$svc.service"
  if [ ! -f "/etc/systemd/system/$unit" ]; then
    echo "➖ $svc: не установлена"
    continue
  fi
  # stop вызывается всегда, без проверки is-active: служба, которая падает и ждёт
  # перезапуска (Restart=always), активной не считается, но без stop запустится снова.
  if sudo systemctl stop "$unit"; then
    echo "✅ $svc остановлена"
  else
    echo "❌ не удалось остановить $unit"
    FAILED+=("$svc")
  fi
done

if [ ${#FAILED[@]} -gt 0 ]; then
  echo "⚠️  Не остановлены: ${FAILED[*]}"
  exit 1
fi
