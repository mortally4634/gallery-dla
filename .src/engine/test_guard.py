#!/usr/bin/env python3
# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Tests for waiting and renewing: python3 .src/engine/test_guard.py"""

import json
import os
import sys
import threading
import unittest
from email.utils import formatdate
from unittest import mock

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path[:0] = [HERE, os.path.join(os.path.dirname(HERE), "gallery-dl")]

from requests.cookies import RequestsCookieJar  # noqa: E402
import gdla_engine  # noqa: E402
import gdla_guard  # noqa: E402


class Clock():

    def __init__(self):
        self.now = 1.8e9

    def __call__(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds


def reply(**headers):
    return mock.Mock(headers={
        k.replace("_", "-"): v for k, v in headers.items()})


class TestLimits(unittest.TestCase):

    def setUp(self):
        self.clock = Clock()
        self.events = []
        self.limits = gdla_guard.Limits(
            lambda type, **data: self.events.append((type, data)),
            3600.0, self.clock, self.clock.sleep)

    def test_waits_longer_each_time(self):
        waits = []
        while True:
            started = self.limits.enter("a")
            if not self.limits.limited("a", started):
                break
            waits.append(self.events[-1][1]["n"])
        self.assertEqual(waits[:5], sorted(waits[:5]))
        self.assertLessEqual(max(waits), 990)
        self.assertTrue(30 <= waits[0] <= 33, waits)
        self.assertGreater(sum(waits), 3500)
        self.assertLessEqual(sum(waits), 3605)
        self.assertEqual(self.events[-1][0], "gaveup")
        # nothing more until the site answers again
        self.assertFalse(self.limits.limited("a", self.limits.enter("a")))
        self.limits.succeeded("a", self.limits.enter("a"))
        self.assertTrue(self.limits.limited("a", self.limits.enter("a")))

    def test_one_wait_for_all_threads(self):
        started = [self.limits.enter("a") for _ in range(8)]
        self.clock.now += 1
        for s in started:
            self.assertTrue(self.limits.limited("a", s))
        self.assertEqual(len(self.events), 1)
        before = self.clock.now
        self.assertGreaterEqual(self.limits.enter("a") - before, 30)
        # and then one after another
        first = self.clock.now
        self.assertGreaterEqual(self.limits.enter("a") - first, 1)
        # other sites go on
        now = self.clock.now
        self.assertEqual(self.limits.enter("b"), now)

    def test_pace_recovers(self):
        self.limits.limited("a", self.limits.enter("a"))
        for _ in range(200):
            self.limits.succeeded("a", self.limits.enter("a"))
        self.assertEqual(self.limits.host("a").pace, 0)

    def test_what_the_site_asks_for(self):
        now = self.clock.now
        for headers, want in (
            ({"Retry_After": "90"}, 90),
            ({"Retry_After": formatdate(now + 50, usegmt=True)}, 50),
            ({"Retry_After": "soon"}, None),
            ({"x_rate_limit_reset": str(now + 70)}, 70),
            ({"x_ratelimit_reset": "40", "x_ratelimit_remaining": "0"}, 40),
            ({"x_ratelimit_reset": "40", "x_ratelimit_remaining": "9"}, None),
            ({"x_rate_limit_reset": str(now - 70)}, 0),
            ({}, None),
        ):
            self.assertEqual(self.limits.asked(reply(**headers)), want)

    def test_never_at_once(self):
        """Retry-After: 0 must not become a flood of requests"""
        for _ in range(5):
            self.limits.limited(
                "a", self.limits.enter("a"), reply(Retry_After="0"))
        self.assertEqual(
            [data["n"] for _, data in self.events], [2, 4, 8, 16, 32])

    def test_asks_for_too_long(self):
        self.assertFalse(self.limits.limited(
            "a", self.limits.enter("a"), reply(Retry_After="86400")))
        self.assertEqual(self.events[0][0], "gaveup")

    def test_unreachable(self):
        check = self.limits.unreachable
        never = mock.Mock(return_value=False)
        # a site that never answered may not exist
        self.assertFalse(check("a", self.clock.now, 0, never))
        self.limits.answered("a")
        self.clock.now += 1
        since, tries = self.clock.now, 0
        while check("a", since, tries, never):
            tries += 1
        self.assertGreater(self.clock.now - since, 3500)
        self.assertFalse(check("a", self.clock.now, 0, never))
        # only one request fails, the others get through
        self.limits.answered("a")
        self.clock.now += 1
        since = self.clock.now
        self.assertTrue(check("a", since, 0, never))
        self.limits.answered("a")
        self.assertFalse(check("a", since, 1, never))
        # the server is there, but does not like this request
        self.clock.now += 1
        self.assertFalse(check("a", self.clock.now, 3, lambda: True))

    def test_server_errors_have_a_budget(self):
        self.assertFalse(self.limits.broken("a", 0))  # never worked
        self.limits.succeeded("a", self.limits.enter("a"))
        start = self.clock.now
        for _ in range(100):
            for tries in range(4):
                if not self.limits.broken("a", tries):
                    break
        self.assertLessEqual(self.clock.now - start, 600)


def cookie(name, value, domain=".x.com"):
    return {"name": name, "value": value, "domain": domain, "path": "/",
            "secure": True, "expires": 0}


class TestCookies(unittest.TestCase):

    def make(self, answer=None, **opts):
        """answer is what the browser has when it is asked"""
        start = [cookie("auth_token", "first-token"),
                 cookie("ct0", "first-csrf"), cookie("lang", "en")]

        def emit(type, **data):
            self.asked.append(data["id"])
            lines = [json.dumps({"id": data["id"], "cookies": answer or []})]
            threading.Thread(
                target=self.cookies.listen, args=(lines,)).start()
        self.asked = []
        self.cookies = gdla_guard.Cookies(emit, {
            "cookies": start, "site": "x.com", "login_cookie": "auth_token",
            "can_renew": True, **opts}, gdla_engine.to_cookies)
        self.jar = RequestsCookieJar()
        for c in gdla_engine.to_cookies(start):
            self.jar.set_cookie(c)
        return self.cookies

    def test_renew(self):
        cookies = self.make([cookie("ct0", "second-csrf", "x.com")])
        seen = cookies.adopt(self.jar)
        url = "https://api.x.com/1"
        self.assertTrue(cookies.renew(url, self.jar, seen))
        self.assertEqual(
            [c.value for c in self.jar if c.name == "ct0"], ["second-csrf"])
        headers = {"x-csrf-token": "first-csrf", "a": None, "b": "en"}
        cookies.fix_headers(headers)
        self.assertEqual(
            headers, {"x-csrf-token": "second-csrf", "a": None, "b": "en"})
        # another thread that was refused with the old ones just goes on
        self.assertTrue(cookies.renew(url, self.jar, seen))
        self.assertEqual(self.asked, [1])

    def test_values_that_change_back(self):
        cookies = self.make()
        for value in ("second-csrf", "first-csrf", "second-csrf"):
            cookies.receive([cookie("ct0", value)])
            cookies.adopt(self.jar)
            headers = {"x": "first-csrf", "y": "second-csrf"}
            cookies.fix_headers(headers)
            self.assertEqual(set(headers.values()), {value})

    def test_nothing_newer(self):
        cookies = self.make()
        for _ in range(5):
            self.assertFalse(cookies.renew(
                "https://x.com/", self.jar, cookies.adopt(self.jar)))
        self.assertEqual(self.asked, [1])

    def test_other_sites_do_not_matter(self):
        cookies = self.make([cookie("a", "b", "other.test"),
                             cookie("a", "b", "notx.com")])
        self.assertFalse(cookies.renew(
            "https://x.com/", self.jar, cookies.adopt(self.jar)))

    def test_user_configuration(self):
        cookies = self.make([cookie("ct0", "second-csrf")])
        cookies.disable()
        cookies.receive([cookie("ct0", "second-csrf")])
        seen = cookies.adopt(self.jar)
        self.assertFalse(cookies.renew("https://x.com/", self.jar, seen))
        self.assertFalse(cookies.logged_out(RequestsCookieJar()))
        self.assertEqual(self.jar.get("ct0"), "first-csrf")

    def test_logged_out(self):
        cookies = self.make()
        self.assertFalse(cookies.logged_out(self.jar))
        cookies.adopt(self.jar)
        self.assertFalse(cookies.logged_out(self.jar))
        self.jar.clear(".x.com", "/", "auth_token")
        self.assertTrue(cookies.logged_out(self.jar))
        # a session that was never logged in
        guest = RequestsCookieJar()
        cookies.adopt(guest)
        self.assertFalse(cookies.logged_out(guest))

    def test_rotated(self):
        cookies = self.make()
        cookies.adopt(self.jar)
        self.assertEqual(cookies.rotated(), [])
        for c in gdla_engine.to_cookies([
                cookie("ct0", "site-csrf"), cookie("lang", "deleted"),
                cookie("new", "one"), cookie("ct0", "no", "other.test")]):
            self.jar.set_cookie(c)
        self.assertEqual(
            [(c["name"], c["value"]) for c in cookies.rotated()],
            [("ct0", "site-csrf")])
        cookies.lost = True
        self.assertEqual(cookies.rotated(), [])


class TestVideo(unittest.TestCase):
    """yt-dlp goes on with the next video after any error"""

    def run_ydl(self, messages, renewed=False):
        clock = Clock()
        events = mock.Mock()
        guard = gdla_guard.Guard(
            events, {"patience": 7200}, gdla_engine.to_cookies)
        guard.limits.clock, guard.limits.sleep = clock, clock.sleep
        guard.cookies.renew = mock.Mock(side_effect=[renewed] + [False] * 9)
        messages = list(messages)

        class YDL():
            params = {}
            cookiejar = RequestsCookieJar()
            report_error = report_warning = staticmethod(lambda msg: None)
            calls = 0

            def extract_info(self, url, download=True):
                self.calls += 1
                if messages:
                    self.report_error(messages.pop(0))
                    return None
                return {"id": 1}
            _YoutubeDL__extract_info = extract_info
        ydl = guard.protect(YDL())
        start = clock.now
        result = ydl.extract_info("https://www.youtube.com/watch?v=1")
        return result, ydl.calls, clock.now - start

    def test_limit(self):
        result, calls, took = self.run_ydl([
            "This content isn't available, try again later. The current "
            "session has been rate-limited by YouTube for up to an hour."])
        self.assertEqual((result, calls), ({"id": 1}, 2))
        self.assertGreaterEqual(took, 600)
        self.assertEqual(self.run_ydl(
            ["HTTP Error 429: Too Many Requests"] * 3)[:2], ({"id": 1}, 4))

    def test_login(self):
        msg = "Sign in to confirm you're not a bot"
        self.assertEqual(self.run_ydl([msg], True)[:2], ({"id": 1}, 2))
        self.assertEqual(self.run_ydl([msg], False)[:2], (None, 1))

    def test_other_errors(self):
        self.assertEqual(
            self.run_ydl(["Video unavailable"]), (None, 1, 0))


if __name__ == "__main__":
    unittest.main()
