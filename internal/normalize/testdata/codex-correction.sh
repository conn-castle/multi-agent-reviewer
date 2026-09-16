#!/bin/sh
# Offline native-process fixture: one persisted session, then an exact resume.
if [ "${1:-}" = --version ]; then echo 'codex-cli 0.153.0'; exit; fi
resume=false
last=''
for arg do
  if [ "$arg" = resume ]; then resume=true; fi
done
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output-last-message) last=$2; shift ;;
  esac
  shift
done
prompt=$(cat)
if [ "$resume" = true ]; then
  test -f "$CODEX_HOME/session-marker" || exit 3
  case "$prompt" in *'event must be COMMENT'*) ;; *) exit 4 ;; esac
  body='{"groups":[],"event":"COMMENT","overall_markdown":"Completed."}'
else
  printf 'session retained\n' > "$CODEX_HOME/session-marker"
  body='{"groups":[],"event":"APPROVE","overall_markdown":"Completed."}'
fi
printf '%s\n' '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'
escaped=$(printf '%s' "$body" | sed 's/\\/\\\\/g;s/"/\\"/g')
printf '{"type":"item.completed","item":{"type":"agent_message","text":"%s"}}\n' "$escaped"
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
