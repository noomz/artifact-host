#!/usr/bin/env python3
"""Drive the site data demo page in two real browser contexts.

Called by scripts/data-browser-demo.sh, which starts the stack and publishes
docs/site-data/demo. Args: CONTENT_URL SITE_ID OUT_DIR. Env: AH_DEMO_PASSWORD,
plus ARTIFACT_HOST_URL and ARTIFACT_HOST_TOKEN for the ah CLI. Prints one line
per check and exits 1 if any check fails.
"""
import json
import os
import subprocess
import sys
import time

from playwright.sync_api import sync_playwright

url, site, out = sys.argv[1:4]
password = os.environ["AH_DEMO_PASSWORD"]
ah = os.environ.get("AH_BIN", "ah")
POLL_WINDOW_MS = 2500  # one 2 s poll plus the doc fetch
failed = False


def check(name, ok, detail=""):
	global failed
	print(("ok   " if ok else "FAIL ") + name + (": " + detail if detail else ""), flush=True)
	failed = failed or not ok


def shot(page, name):
	path = os.path.join(out, name + ".png")
	page.screenshot(path=path, full_page=True)
	print("     screenshot " + path, flush=True)


def texts(page):
	return page.eval_on_selector_all(".line .text", "els => els.map(e => e.value)")


def wait_texts(page, want, timeout_ms=POLL_WINDOW_MS):
	"""Waits until every string in want is a line on page; returns ms waited or None."""
	start = time.monotonic()
	try:
		page.wait_for_function(
			"want => { const have = [...document.querySelectorAll('.line .text')].map(e => e.value); return want.every(w => have.includes(w)); }",
			arg=want, timeout=timeout_ms)
	except Exception:
		return None
	return round((time.monotonic() - start) * 1000)


def stored_texts():
	res = subprocess.run([ah, "data", "export", site, "--collection", "lines"], check=True, capture_output=True, text=True)
	return [json.loads(l)["body"]["text"] for l in res.stdout.splitlines() if l.strip()]


def ah_run(*args):
	subprocess.run([ah, *args], check=True, capture_output=True)


with sync_playwright() as p:
	browser = p.chromium.launch()
	tabs = {}
	for who, name in (("A", "Ann"), ("B", "Ben")):
		ctx = browser.new_context(viewport={"width": 900, "height": 640})
		page = ctx.new_page()
		page.statuses = []
		page.console_errors = []
		page.on("response", lambda r, pg=page: pg.statuses.append((r.request.method, r.status)) if "/__ah/data/" in r.url else None)
		page.on("console", lambda m, pg=page: pg.console_errors.append(m.text) if m.type == "error" else None)
		page.goto(url)
		page.fill("input[name=password]", password)
		page.press("input[name=password]", "Enter")
		page.wait_for_selector("#lines", state="attached")
		page.fill("#name", name)
		page.dispatch_event("#name", "change")
		tabs[who] = page
	a, b = tabs["A"], tabs["B"]
	check("both tabs log in with the password and load the page", a.title() == b.title() == "Shared transcript")

	# 1. A adds a line; B sees it within one poll.
	first = "Ann: we start with the budget"
	a.fill("#draft", first)
	with a.expect_response(lambda r: r.request.method == "PUT" and "/__ah/data/lines/" in r.url) as put:
		a.click("#add")
	check("A creates the line", put.value.status == 201, str(put.value.status))
	waited = wait_texts(b, [first])
	check("B sees A's line within one poll", waited is not None, f"{waited} ms")
	shot(a, "1-a-added")
	shot(b, "1-b-sees-line")

	# 2. Both edit the same line. B starts first, A saves first, B gets 409.
	b_input = b.locator(".line .text").nth(texts(b).index(first))
	b_input.click()
	b_input.press("End")
	b_input.type(" and the venue")
	a_input = a.locator(".line .text").nth(texts(a).index(first))
	a_input.fill("Ann: we start with the budget, then dates")
	with a.expect_response(lambda r: r.request.method == "PUT") as put:
		a_input.press("Enter")
	check("A saves its edit", put.value.status == 200, str(put.value.status))
	b.wait_for_timeout(POLL_WINDOW_MS)  # B polls while editing
	b_text = "Ann: we start with the budget and the venue"
	check("B's poll does not overwrite B's open edit", b_input.input_value() == b_text, b_input.input_value())
	check("B's line is marked as changed elsewhere", b.locator(".line.stale").count() == 1)
	with b.expect_response(lambda r: r.request.method == "PUT") as put:
		b_input.press("Enter")
	check("B's save gets 409", put.value.status == 409, str(put.value.status))
	b.wait_for_selector(".conflict:not([hidden])")
	check("B sees both versions", b.locator(".conflict q").all_inner_texts() == ["Ann: we start with the budget, then dates", b_text])
	shot(b, "2-b-conflict")
	with b.expect_response(lambda r: r.request.method == "PUT") as put:
		b.click(".conflict button[data-pick=both]")
	check("Keep both saves B's text as a new line", put.value.status == 201, str(put.value.status))
	both = ["Ann: we start with the budget, then dates", b_text]
	stored = stored_texts()
	check("the server stores both edits", all(t in stored for t in both) and len(stored) == 2, json.dumps(stored))
	waited = wait_texts(a, both)
	check("A sees both edits within one poll", waited is not None, f"{waited} ms")
	check("B shows both edits in order", texts(b) == both, json.dumps(texts(b)))
	check("A shows both edits in order", texts(a) == both, json.dumps(texts(a)))
	shot(a, "2-a-both-edits")
	shot(b, "2-b-both-edits")

	# 3. Data off: the page shows an error and stops editing; data on recovers.
	ah_run("data", "off", site)
	try:
		a.wait_for_selector("#error:not([hidden])", timeout=POLL_WINDOW_MS)
		ok = True
	except Exception:
		ok = False
	check("data off: A shows the error within one poll", ok, a.inner_text("#error") if ok else "")
	check("data off: A disables editing", a.evaluate("document.body.classList.contains('off')"))
	shot(a, "3-a-data-off")
	b.reload()
	b.wait_for_selector("#error:not([hidden])", timeout=POLL_WINDOW_MS)
	check("data off: a fresh load shows the error and no lines", b.locator(".line").count() == 0)
	shot(b, "3-b-reload-data-off")
	ah_run("data", "on", site)
	try:
		a.wait_for_selector("#error", state="hidden", timeout=POLL_WINDOW_MS)
		ok = True
	except Exception:
		ok = False
	check("data on again: A recovers", ok and texts(a) == both, json.dumps(texts(a)))
	check("data on again: B, loaded while data was off, recovers", wait_texts(b, both) is not None, json.dumps(texts(b)))
	shot(a, "3-a-data-on-again")

	# 4. The owner clears data: each page gets one 410, reloads from since=0,
	# and keeps polling.
	ah_run("data", "clear", site)
	for who, page in tabs.items():
		try:
			page.wait_for_function("document.querySelectorAll('.line').length === 0", timeout=POLL_WINDOW_MS)
			ok = True
		except Exception:
			ok = False
		check(f"clear: {who} shows no lines within one poll", ok and page.locator("#error").is_hidden())
	shot(b, "4-b-after-clear")
	after = "Ben: second take"
	b.fill("#draft", after)
	with b.expect_response(lambda r: r.request.method == "PUT") as put:
		b.click("#add")
	waited = wait_texts(a, [after])
	check("clear: polling resumes, A sees B's new line within one poll", put.value.status == 201 and waited is not None, f"{waited} ms")
	for who, page in tabs.items():
		gone = sum(1 for s in page.statuses if s[1] == 410)
		check(f"clear: {who} got exactly one 410", gone == 1, str(gone))
	shot(a, "4-a-new-line-after-clear")

	for who, page in tabs.items():
		conflicts = [s for s in page.statuses if s[1] == 409]
		csp = [e for e in page.console_errors if "Content Security Policy" in e or "Refused to" in e]
		check(f"{who}: no CSP violations", not csp, json.dumps(csp))
		print(f"     {who}: {len(page.statuses)} data requests, {len(conflicts)} answered 409", flush=True)
	browser.close()

sys.exit(1 if failed else 0)
