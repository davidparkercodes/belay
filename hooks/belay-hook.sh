#!/usr/bin/env bash
# Belay hook for Claude Code
#
# Register it for PostToolUse, SessionStart, SessionEnd and UserPromptSubmit.
# It reads the hook JSON from stdin and tells the Belay daemon what happened.
#
# Env:
#   BELAY_BIN           - path to the belay binary (default: PATH, then common install dirs)
#   BELAY_HOOK_DISABLE  - set to 1 to make this hook a no-op on this machine
#
# PostToolUse on Write, Edit or NotebookEdit records the written file with exact
# attribution: model, effort, subagent id and the editing tool travel with it.
# SessionStart and SessionEnd mark the session's lifecycle, UserPromptSubmit
# names the session after its first prompt, and every other hook event links the
# calling agent process to the session id (so shell writes are attributed too)
# and keeps the session's model and effort current.

set -uo pipefail

[ "${BELAY_HOOK_DISABLE:-}" = 1 ] && exit 0

PAYLOAD=$(cat)

ARGS=()
while IFS= read -r -d '' item; do
  ARGS+=("$item")
done < <(python3 -c '
import json, os, re, sys

try:
    p = json.loads(sys.argv[1])
except Exception:
    sys.exit(0)

event = p.get("hook_event_name", "") or ""
tool = p.get("tool_name", "") or ""
sid = p.get("session_id", "") or ""
cwd = p.get("cwd", "") or ""
if not sid:
    sys.exit(0)

effort = p.get("effort")
if isinstance(effort, dict):
    effort = effort.get("level", "")
ctx = []
for flag, value in (
    ("--model", p.get("model")),
    ("--effort", effort),
    ("--agent-id", p.get("agent_id")),
    ("--agent-type", p.get("agent_type")),
    ("--parent-session", sid if p.get("agent_id") else ""),
):
    if isinstance(value, str) and value:
        ctx += [flag, value]

def emit(mode, base, extra):
    sys.stdout.write("\0".join([mode, cwd, str(len(base))] + base + extra) + "\0")

if event == "PostToolUse" and tool in ("Write", "Edit", "MultiEdit", "NotebookEdit"):
    ti = p.get("tool_input") or {}
    fp = ti.get("file_path") or ti.get("notebook_path") or ""
    if not fp:
        sys.exit(0)
    if not os.path.isabs(fp) and cwd:
        fp = os.path.join(cwd, fp)
    tr = p.get("tool_response")
    op = "modify"
    if tool == "Write" and isinstance(tr, dict) and tr.get("type") == "create":
        op = "create"
    emit("RECORD", [fp, "-o", op, "--tool", "claude-code", "--session", sid], ["--edit-tool", tool] + ctx)
    sys.exit(0)

extra = ["--cwd", cwd] if cwd else []
if event == "SessionStart":
    extra += ["--lifecycle", "start"]
elif event == "SessionEnd":
    extra += ["--lifecycle", "end"]
elif event == "UserPromptSubmit":
    prompt = str(p.get("prompt", "") or "")
    prompt = re.sub(r"<(task-notification|system-reminder|local-command-stdout|local-command-caveat)\b.*?</\1>", " ", prompt, flags=re.S)
    prompt = " ".join(prompt.split())[:400]
    if prompt:
        extra += ["--title", prompt]
emit("LINK", ["sessions", "link", sid, "--tool", "claude-code", "--quiet"], extra + ctx)
' "$PAYLOAD" 2>/dev/null)

[ "${#ARGS[@]}" -lt 4 ] && exit 0

MODE="${ARGS[0]}"
CWD="${ARGS[1]}"
NBASE="${ARGS[2]}"
BELAY_ARGS=("${ARGS[@]:3}")
BASE_ARGS=("${ARGS[@]:3:$NBASE}")

BELAY_BIN="${BELAY_BIN:-}"
if [ -z "$BELAY_BIN" ]; then
  BELAY_BIN=$(command -v belay 2>/dev/null || true)
fi
if [ -z "$BELAY_BIN" ]; then
  for candidate in \
    "$(dirname "$0")/../bin/belay" \
    "$HOME/go/bin/belay" \
    "$HOME/.local/bin/belay" \
    "/usr/local/bin/belay" \
    "/opt/homebrew/bin/belay" \
    "/home/linuxbrew/.linuxbrew/bin/belay"; do
    if [ -x "$candidate" ]; then
      BELAY_BIN="$candidate"
      break
    fi
  done
fi

[ -z "$BELAY_BIN" ] && exit 0

# The belay call below runs detached and outlives this script, so it cannot find
# the agent by walking its own parents; resolve the agent process now.
AGENT_PID="${CLAUDE_PID:-}"
if [ -z "$AGENT_PID" ]; then
  AGENT_PID=$(ps -o ppid= -p "$PPID" 2>/dev/null | tr -d ' ')
fi
case "$AGENT_PID" in
  ''|*[!0-9]*|0|1) ;;
  *)
    BELAY_ARGS+=(--pid "$AGENT_PID")
    BASE_ARGS+=(--pid "$AGENT_PID")
    ;;
esac

# Fire and forget so the agent never waits on Belay. A belay older than these
# hooks rejects the newer flags, so retry with the original ones.
if [ "$MODE" = "LINK" ]; then
  (
    cd "${CWD:-.}" 2>/dev/null || exit 0
    "$BELAY_BIN" "${BELAY_ARGS[@]}" || "$BELAY_BIN" "${BASE_ARGS[@]}"
  ) &>/dev/null &
  exit 0
fi

( "$BELAY_BIN" record "${BELAY_ARGS[@]}" || "$BELAY_BIN" record "${BASE_ARGS[@]}" ) &>/dev/null &

exit 0
