#!/bin/sh
# Fake `claude -p` for tests: writes a file, commits, prints a stream-json sequence.
# The prompt is the first arg after -p. stdin is never read.
# Anything other than `-p <prompt>` (e.g. `--version` from the status op) must not
# touch git: the test process cwd is the real repo.
if [ "$1" != "-p" ]; then echo "2.0.0 (Claude Code fake)"; exit 0; fi
# Never commit outside a temp dir.
case "$(pwd)" in
  /tmp/*|/private/tmp/*|/var/folders/*|/private/var/folders/*|"${TMPDIR%/}"/*) ;;
  *) echo "fake-claude: refusing to run in $(pwd)" >&2; exit 3 ;;
esac
prompt="$2"
echo "{\"type\":\"system\",\"subtype\":\"hook_started\",\"session_id\":\"sess-1\"}"
echo "{\"type\":\"system\",\"subtype\":\"init\",\"session_id\":\"sess-1\",\"cwd\":\"$(pwd)\",\"tools\":[\"Read\",\"Edit\"]}"
echo "{\"type\":\"assistant\",\"message\":{\"role\":\"assistant\",\"content\":[{\"type\":\"text\",\"text\":\"Creating hello.txt\"},{\"type\":\"tool_use\",\"id\":\"t1\",\"name\":\"Write\",\"input\":{\"file_path\":\"hello.txt\"}}]},\"session_id\":\"sess-1\"}"
case "$prompt" in
  *DIRTY*) echo "dirty" > dirty.txt ;;
  *) echo "hello from $prompt" > hello.txt; git add -A; git commit -q -m "feat: add hello" ;;
esac
case "$prompt" in
  *MERGE*) git push -q origin HEAD:main ;;
esac
case "$prompt" in
  *ASK*) res="Which file should I edit?" ;;
  *) res="Done: created hello.txt" ;;
esac
echo "{\"type\":\"result\",\"subtype\":\"success\",\"is_error\":false,\"result\":\"$res\",\"session_id\":\"sess-1\",\"total_cost_usd\":0.0123,\"num_turns\":2,\"permission_denials\":[]}"
