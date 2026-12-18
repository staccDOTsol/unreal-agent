#!/usr/bin/env python3
"""One-turn E2E feature UAT: queues commands, submits a real UI prompt to
Skydive, and asserts everything executes inside that live session."""
import json, re, time, urllib.request, sys, os, subprocess

DC_LOG = "/tmp/sky_dc.log"
ADMIN = "http://127.0.0.1:8599"
D = os.path.dirname(os.path.abspath(__file__))

FRESH = [
    ("u_clear", {"type": "computer.annotations.clear"}),
    ("u_pen", {"type": "computer.ink", "tool": "pen", "color": "#22ccff", "size": 6,
               "points": ["120,180", "320,180", "320,260"]}),
    ("u_text1", {"type": "computer.ink", "tool": "text1", "color": "#ffcc00", "size": 22,
                 "points": ["120,300"], "text": "UAT OK"}),
    ("u_eraser", {"type": "computer.ink", "tool": "eraser", "points": ["130,185", "150,185"]}),
    ("u_sel", {"type": "computer.ink", "tool": "selection", "points": ["120,160", "360,280"]}),
    ("u_task_act", {"type": "computer.task.activate", "task_id": 1}),
    ("u_task_dis", {"type": "computer.task.dismiss", "task_id": 1}),
    ("u_task_fin", {"type": "computer.task.finish", "task_id": 1}),
    ("u_cc", {"type": "computer.confirm.cancel"}),
    ("u_canvas", {"type": "computer.canvas.list"}),
    ("u_inspect", {"type": "computer.inspect"}),
]
STALE = [
    ("s_press_char", {"type": "computer.press", "character": "a"}),
    ("s_press_key", {"type": "computer.press", "key": "a"}),
    ("s_click", {"type": "computer.click", "x": 500, "y": 500, "button": "left"}),
    ("s_text", {"type": "computer.text", "text": "UAT"}),
    ("s_ink_style", {"type": "computer.ink", "tool": "pen", "color": "#ff3355", "size": 7.5,
                     "points": ["60,60", "200,60"]}),
    ("s_rect", {"type": "computer.rect", "from": [100, 100], "to": [200, 160], "drawing_id": "R1"}),
    ("u_sleep", {"type": "computer.sleep", "ms": 50}),
    ("u_wait", {"type": "computer.wait", "timestamp": 1.0}),
    # remaining validated payloads from the docs wire matrix (stale = wire-valid)
    ("s_scroll", {"type": "computer.scroll", "dy": 10, "dx": 0}),
    ("s_drag", {"type": "computer.drag", "from": [100, 100], "to": [300, 300], "button": "left"}),
    ("s_angle", {"type": "computer.angle", "degrees": 30}),
    ("s_label", {"type": "computer.label", "at": [100, 100], "text": "hi"}),
    ("s_fill", {"type": "computer.fill", "from": [60, 60], "to": [200, 200], "drawing_id": "F1"}),
    ("s_box", {"type": "computer.box", "from": [60, 60], "to": [200, 200], "drawing_id": "B1"}),
    ("s_line", {"type": "computer.line", "from": [60, 60], "to": [200, 200], "drawing_id": "L1"}),
    ("s_platter", {"type": "computer.platter", "from": [60, 60], "to": [240, 180], "drawing_id": "P1"}),
    ("s_circle", {"type": "computer.circle", "center": [200, 200], "radius": 40, "drawing_id": "C1"}),
    ("s_arc", {"type": "computer.arc", "center": [200, 200], "radius": 40, "start_degrees": 0, "end_degrees": 90, "drawing_id": "A1"}),
    ("s_release", {"type": "computer.release"}),
    ("s_stop", {"type": "computer.stop"}),
    ("s_click_double", {"type": "computer.click", "x": 500, "y": 500, "button": "left", "count": 2}),
    # statically inferred from binary CodingKeys (candidate payloads; stale = wire-valid)
    ("s_move", {"type": "computer.move", "x": 500, "y": 300, "absolute": True}),
    ("s_hotkey", {"type": "computer.hotkey", "name": "spotlight"}),
    ("s_polyline", {"type": "computer.polyline", "points": [[100, 100], [200, 200]], "style": {"color": "#ff3b30", "width": 6}, "drawing_id": "PL1"}),
    ("s_canvas", {"type": "computer.canvas", "canvas_id": "c1", "title": "Scratch", "origin": [100, 100], "size": [400, 300]}),
]
NEG = [
    ("n_rect_bare", {"type": "computer.rect"}, "invalid_command"),
    ("n_ink_bare", {"type": "computer.ink"}, "invalid_command"),
    ("n_ink_bad", {"type": "computer.ink", "tool": "pen", "size": 16,
                   "points": ["60,60", "120,60"]}, "Invalid pen size"),
]
# hangup ends the app's turn/session even when stale, so it must be the very
# last command; it may close the session gracefully instead of returning a result.
HANGUP = [("s_hangup", {"type": "computer.hangup"})]
# Informational probe variants for schemas not yet pinned down. They are queued
# as stale commands and reported under report["probes"] without affecting exit.
PROBES = [
    ("p_move_at", {"type": "computer.move", "at": [500, 300]}),
    ("p_move_to", {"type": "computer.move", "to": [500, 300]}),
    ("p_move_origin", {"type": "computer.move", "origin": [500, 300]}),
    ("p_move_center", {"type": "computer.move", "center": [500, 300]}),
    ("p_move_xy_speed", {"type": "computer.move", "x": 500, "y": 300, "speed": 800}),
    ("p_move_xy_str", {"type": "computer.move", "x": "500", "y": "300"}),
    ("p_move_xy_rel", {"type": "computer.move", "x": 500, "y": 300, "relative": True}),
    ("p_move_rel_pt", {"type": "computer.move", "relative": [500, 300]}),
    ("p_move_abs_pt", {"type": "computer.move", "absolute": [500, 300]}),
    ("p_move_fromto", {"type": "computer.move", "from": [100, 100], "to": [500, 300]}),
    ("p_move_points", {"type": "computer.move", "points": [[500, 300]]}),
    ("p_move_xy_abs_speed", {"type": "computer.move", "x": 500, "y": 300, "absolute": True, "speed": 800}),
    ("p_move_xy_both", {"type": "computer.move", "x": 500, "y": 300, "absolute": True, "relative": False}),
    ("p_move_xy_ms", {"type": "computer.move", "x": 500, "y": 300, "ms": 100}),
    ("p_move_xy_button", {"type": "computer.move", "x": 500, "y": 300, "button": "left"}),
    ("p_move_points_str", {"type": "computer.move", "points": ["500,300"]}),
    ("p_move_points_str2", {"type": "computer.move", "points": ["500,300", "500,300"]}),
    ("p_move_xy_plus", {"type": "computer.move", "x": "+10", "y": "-5"}),
    ("p_move_abs_at", {"type": "computer.move", "absolute": True, "at": [500, 300]}),
    ("p_move_abs_to", {"type": "computer.move", "absolute": True, "to": [500, 300]}),
    ("p_move_from_only", {"type": "computer.move", "from": [500, 300]}),
    ("p_move_xy_fromto", {"type": "computer.move", "x": 500, "y": 300, "from": [100, 100], "to": [500, 300]}),
    ("p_move_at_obj", {"type": "computer.move", "at": {"x": 500, "y": 300}}),
    ("p_move_origin_obj", {"type": "computer.move", "origin": {"x": 500, "y": 300}}),
    ("p_move_xy_abs_false", {"type": "computer.move", "x": 500, "y": 300, "absolute": False}),
    ("p_move_to_speed", {"type": "computer.move", "to": [500, 300], "speed": 800}),
    ("p_move_fromto_speed", {"type": "computer.move", "from": [100, 100], "to": [500, 300], "speed": 800}),
    ("p_move_flat_point", {"type": "computer.move", "points": [500, 300]}),
    ("p_move_xy_abs_points", {"type": "computer.move", "points": [[500, 300]], "absolute": True}),
    ("p_move_fromto_abs", {"type": "computer.move", "from": [100, 100], "to": [500, 300], "absolute": True}),
    ("p_move_x_y_abs_rel", {"type": "computer.move", "x": 500, "y": 300, "absolute": True, "relative": True}),
    # binary nested-coordinate decoder: x/y are objects with absolute/relative keys
    ("p_move_xobj_abs", {"type": "computer.move", "x": {"absolute": 500}, "y": {"absolute": 300}}),
    ("p_move_xobj_rel", {"type": "computer.move", "x": {"relative": 10}, "y": {"relative": -5}}),
    ("p_move_xobj_both", {"type": "computer.move", "x": {"absolute": 500, "relative": 0}, "y": {"absolute": 300, "relative": 0}}),
    ("p_move_xobj_absrel", {"type": "computer.move", "x": {"absolute": 500, "relative": 10}, "y": {"absolute": 300, "relative": 10}}),
    ("p_move_xobj_y_num", {"type": "computer.move", "x": {"absolute": 500}, "y": 300}),
    ("p_move_xobj_rel_abs", {"type": "computer.move", "x": {"relative": 10, "absolute": 500}, "y": {"relative": -5, "absolute": 300}}),
    ("p_poly_str_did", {"type": "computer.polyline", "points": ["100,100", "200,200"], "drawing_id": "PL1"}),
    ("p_poly_arr_did", {"type": "computer.polyline", "points": [[100, 100], [200, 200]], "drawing_id": "PL1"}),
    ("p_poly_arr_style", {"type": "computer.polyline", "points": [[100, 100], [200, 200]], "style": {"color": "#ff3b30", "width": 6}, "drawing_id": "PL1"}),
    ("p_poly_flat", {"type": "computer.polyline", "points": [[100, 100], [200, 200]], "color": "#ff3b30", "width": 6, "drawing_id": "PL1"}),
    ("p_poly_fromto", {"type": "computer.polyline", "from": [100, 100], "to": [200, 200], "drawing_id": "PL1"}),
    ("p_canvas_id", {"type": "computer.canvas", "canvas_id": "c1"}),
    ("p_canvas_title", {"type": "computer.canvas", "title": "Scratch"}),
    ("p_canvas_origin_size", {"type": "computer.canvas", "canvas_id": "c1", "title": "Scratch", "origin": [100, 100], "size": [400, 300]}),
    ("p_canvas_action", {"type": "computer.canvas", "action": "open", "canvas_id": "c1", "title": "Scratch", "origin": [100, 100]}),
    ("p_canvas_points", {"type": "computer.canvas", "canvas_id": "c1", "points": [[100, 100], [400, 300]]}),
    ("p_canvas_xy", {"type": "computer.canvas", "canvas_id": "c1", "title": "Scratch", "x": 100, "y": 100, "width": 400, "height": 300}),
]


def post(path, obj):
    req = urllib.request.Request(ADMIN + path, data=json.dumps(obj).encode(),
                                 headers={"Content-Type": "application/json"})
    return json.loads(urllib.request.urlopen(req, timeout=10).read())


def log_text():
    try:
        return open(DC_LOG, errors="replace").read()
    except FileNotFoundError:
        return ""


def statuses(prefix):
    log = log_text()
    out, errs = {}, []
    for line in log.splitlines():
        if prefix not in line:
            continue
        m = re.search(r'data=(\{.*\})\s*$', line)
        if not m:
            continue
        try:
            d = json.loads(m.group(1))
        except Exception:
            continue
        if d.get("type") == "computer.command.results":
            for r in d.get("results", []):
                cid = r.get("command_id", "")
                if cid == prefix or cid.startswith(prefix + "_"):
                    out[cid] = r.get("status", "?") + ("/" + r["code"] if r.get("code") else "")
        if d.get("type") == "client.error":
            cid = d.get("command_id", "")
            if cid == prefix or cid.startswith(prefix + "_"):
                errs.append(d.get("message", ""))
    return out, errs


def main():
    t0 = time.time()
    report = {"tests": [], "passed": 0, "failed": 0}

    def record(name, ok, detail):
        report["tests"].append({"name": name, "ok": bool(ok), "detail": detail})
        report["passed" if ok else "failed"] += 1
        print(("PASS " if ok else "FAIL ") + name + " :: " + str(detail)[:140])

    # wait for a live, idle session (reconnect after previous close if needed)
    for _ in range(60):
        try:
            st = json.loads(urllib.request.urlopen(ADMIN + "/status", timeout=3).read())
            if st.get("dc") and not st.get("busy"):
                break
        except Exception:
            pass
        time.sleep(0.3)
    else:
        print("FAIL(early): no live idle session")
        sys.exit(1)

    cmds = ([{"name": n, "command": c, "stale": False} for n, c in FRESH] +
            [{"name": n, "command": c, "stale": True} for n, c in STALE] +
            [{"name": n, "command": c, "stale": True} for n, c in PROBES] +
            [{"name": n, "command": c, "stale": n != "n_ink_bad"} for n, c, _ in NEG] +
            [{"name": n, "command": c, "stale": True} for n, c in HANGUP])
    post("/queue", {"answer": "Suite complete.", "commands": cmds})

    # submit the prompt through the REAL app UI (types in launcher + Enter)
    P = subprocess.run(["pgrep", "-f", "Skydive.app/Contents/MacOS/Skydive"], capture_output=True, text=True).stdout.split()[0]
    ax = subprocess.run([D + "/bin/axdump", P], capture_output=True, text=True).stdout
    if "Instructions" not in ax:
        subprocess.run([D + "/bin/pressbtn", P, "1"], capture_output=True)
        time.sleep(0.4)
    subprocess.run([D + "/bin/typefocus", P, "say UAT"], capture_output=True)
    time.sleep(0.2)
    subprocess.run([D + "/bin/key", P, "36", "1048576"], capture_output=True)

    # wait for the app's own input.text.append to reach the engine
    t = time.time()
    while time.time() - t < 5:
        if "input.text.append" in log_text():
            break
        time.sleep(0.15)
    else:
        print("FAIL(early): UI prompt not submitted to engine")
        sys.exit(1)
    # wait for the answer turn to start (canned answer arrives near-instantly)
    t = time.time()
    while time.time() - t < 6:
        if "answer: Suite complete." in log_text():
            break
        time.sleep(0.1)
    else:
        print("FAIL(early): turn did not start")
        sys.exit(1)

    # wait for all suite results; fail fast if nothing shows up in 5s
    t = time.time()
    while time.time() - t < 12:
        st_any = any(statuses(n)[0] or statuses(n)[1] for n, _ in FRESH)
        if st_any and all(statuses(n)[0] or statuses(n)[1] for n, _ in FRESH) and \
           all(statuses(n)[0] or statuses(n)[1] for n, _ in STALE) and \
           all(statuses(n)[0] or statuses(n)[1] for n, _ in PROBES) and \
           all(statuses(n)[0] or statuses(n)[1] for n, _, _ in NEG):
            break
        if not st_any and time.time() - t > 5:
            print("FAIL(early): no command results in 5s")
            sys.exit(1)
        time.sleep(0.2)
    print(f"suite results in {time.time() - t:.1f}s")

    for name, cmd in FRESH:
        st, er = statuses(name)
        vals = list(st.values())
        invalid = any("invalid_command" in v for v in vals) or any("Invalid Skydive command" in e for e in er)
        executed = (any("succeeded" in v for v in vals)
                    or any(e.startswith("Could not execute") for e in er)
                    or any(k in v for v in vals for k in ("inspection_pending", "inspection_timeout")))
        record(name, (not invalid) and executed,
               {"statuses": vals[:3], "errors": [e[:110] for e in er[:2]]})
    for name, cmd in STALE:
        st, er = statuses(name)
        vals = list(st.values())
        invalid = any("invalid_command" in v for v in vals) or any("Invalid Skydive command" in e for e in er)
        good = any("stale_context" in v for v in vals) and not invalid
        record(name, good, {"statuses": vals[:3], "errors": [e[:110] for e in er[:2]]})
    for name, cmd, expect in NEG:
        st, er = statuses(name)
        joined = " ".join(er) + " " + " ".join(st.values())
        record(name, expect in joined, {"statuses": list(st.values())[:3], "errors": [e[:140] for e in er[:2]]})
    for name, cmd in HANGUP:
        st, er = statuses(name)
        vals = list(st.values())
        invalid = any("invalid_command" in v for v in vals) or any("Invalid Skydive command" in e for e in er)
        good = (not invalid) and (any("stale_context" in v for v in vals) or (not vals and not er))
        record(name, good, {"statuses": vals[:3], "errors": [e[:140] for e in er[:2]]})
    report["probes"] = []
    for name, cmd in PROBES:
        st, er = statuses(name)
        vals = list(st.values())
        probe = {"name": name, "statuses": vals[:3], "errors": [e[:140] for e in er[:2]]}
        report["probes"].append(probe)
        print("PROBE " + name + " :: " + str(probe)[:150])

    report["when"] = time.strftime("%Y-%m-%d %H:%M:%S")
    report["elapsed_s"] = round(time.time() - t0, 1)
    out = os.path.join(D, "uat_report.json")
    json.dump(report, open(out, "w"), indent=1)
    print(f"\n== SUITE: {report['passed']} passed, {report['failed']} failed in {report['elapsed_s']}s -> {out}")
    sys.exit(0 if report["failed"] == 0 else 1)


if __name__ == "__main__":
    main()
