#!/bin/bash
# Отключение автозапуска systemd-служб cbrmedia на сервере (Ubuntu).
#
#   services/deploy/disable.sh                 все службы: recorder tbot api converter
#   services/deploy/disable.sh recorder api    только перечисленные
#
# Только disable: после перезагрузки сервера службы не запустятся, но работающие
# сейчас продолжают работать — их останавливает services/deploy/stop.sh.
# Включить обратно: sudo systemctl enable --now cbr-<служба> или services/deploy/install.sh.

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
  if ! sudo systemctl disable "$unit" >/dev/null 2>&1; then
    echo "❌ не удалось отключить $unit"
    FAILED+=("$svc")
    continue
  fi
  # activating — служба упала и ждёт перезапуска (Restart=always): она тоже ещё не остановлена.
  state="$(systemctl is-active "$unit" 2>/dev/null)"
  case "$state" in
    active | activating | reloading)
      echo "✅ $svc отключена (ещё работает — остановить: services/deploy/stop.sh $svc)"
      ;;
    *)
      echo "✅ $svc отключена"
      ;;
  esac
done

if [ ${#FAILED[@]} -gt 0 ]; then
  echo "⚠️  Не отключены: ${FAILED[*]}"
  exit 1
fi
