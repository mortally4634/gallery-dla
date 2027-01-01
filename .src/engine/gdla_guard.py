# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Keeps a download going when a site gets in the way

Limits   waits when a site limits requests or cannot be reached
Cookies  takes over cookies the browser has renewed since the start
install  makes gallery-dl and yt-dlp use both
"""

import json
import queue
import random
import re
import socket
import threading
import time
import weakref
from email.utils import parsedate_to_datetime
from urllib.parse import urlsplit

# what sites say with a status other than 429, e.g. Instagram with 401
LIMIT_TEXT = re.compile(
    rb"(?i)wait a few minutes|too many requests|rate.?limit")
LOGIN_PATH = re.compile(
    r"(?i)(^|/)(log-?in|sign-?in|checkpoint)(/|\.|$)")

# the same in yt-dlp's messages
VIDEO_LIMIT = re.compile(
    r"(?i)HTTP Error 429|too many requests|rate.?limited")
VIDEO_LOGIN = re.compile(
    r"(?i)HTTP Error 40[13]|sign in to|log.?in required|registered users|"
    r"--cookies|cookies are no longer valid")

OUTAGE = {502, 503, 504, 520, 521, 522, 523, 524}
LONGEST = 900.0        # seconds to wait at once, unless the site says more
OUTAGE_BUDGET = 600.0  # seconds to spend on a site's server errors


def host_of(url):
    try:
        return (urlsplit(url).hostname or "").lower()
    except ValueError:
        return ""


class Host():
    """What is known about one server"""

    def __init__(self):
        self.until = 0.0      # no requests before this time
        self.blocked = 0.0    # when it last limited us
        self.streak = 0       # limits since the last good answer
        self.waited = 0.0     # seconds waited for those
        self.gave_up = False
        self.pace = 0.0       # seconds between requests
        self.next = 0.0
        self.good = 0
        self.answered = 0.0   # when it last said anything
        self.lost = False     # gave up on reaching it
        self.outage = 0.0     # seconds spent on server errors


class Limits():
    """Decides when a request may be sent, for all threads together"""

    def __init__(self, emit, patience, clock=time.time, sleep=time.sleep):
        self.emit = emit
        self.patience = patience
        self.clock = clock
        self.sleep = sleep
        self.lock = threading.Lock()
        self.hosts = {}

    def host(self, name):
        try:
            return self.hosts[name]
        except KeyError:
            return self.hosts.setdefault(name, Host())

    def enter(self, name):
        """Wait for a server's turn and return the time"""
        reserved = False
        while True:
            with self.lock:
                host = self.host(name)
                now = self.clock()
                delay = host.until - now
                if delay <= 0:
                    if reserved or not host.pace:
                        return now
                    start = max(now, host.next)
                    host.next = start + host.pace
                    reserved = True
                    delay = start - now
                    if delay <= 0:
                        return now
            # in short steps, since computers can be put to sleep meanwhile
            self.sleep(min(delay, 5.0))

    def succeeded(self, name, started):
        with self.lock:
            host = self.host(name)
            if started < host.blocked:
                return  # sent before the limit
            host.streak = 0
            host.waited = 0.0
            host.gave_up = False
            host.good += 1
            if host.pace and host.good % 20 == 0:
                host.pace = host.pace * 0.7 if host.pace > 0.3 else 0.0

    def limited(self, name, started, response=None, reason="", least=0.0):
        """Note that a server limits requests. True if it is worth waiting"""
        with self.lock:
            host = self.host(name)
            if host.gave_up:
                return False
            if started < host.blocked:
                return True  # another request was told before
            host.streak += 1
            left = self.patience - host.waited
            asked = self.asked(response)
            if asked is None:
                seconds = max(least, min(LONGEST, 30.0 * 2**(host.streak-1)))
                seconds *= 1.0 + random.random() / 10.0
                if left >= 10.0:
                    seconds = min(seconds, left)
            else:
                # a little longer, and never at once
                seconds = max(asked + 1.0, min(2.0**host.streak, 60.0))
            if seconds > left:
                host.gave_up = True
            else:
                now = self.clock()
                host.blocked = now
                host.until = now + seconds
                host.next = host.until
                host.waited += seconds
                host.pace = min(30.0, max(1.0, host.pace * 2.0))
                host.good = 0
            gave_up = host.gave_up
        name = name.removeprefix("yt-dlp:")
        if gave_up:
            self.emit("gaveup", url=name, n=int(seconds))
        else:
            self.emit("wait", url=name, n=int(seconds + 0.5),
                      msg=reason or "the site limits requests")
        return not gave_up

    def asked(self, response):
        """Return the seconds a server asks to wait, or None"""
        if response is None:
            return None
        headers = response.headers
        if value := headers.get("Retry-After"):
            try:
                return max(0.0, float(value))
            except ValueError:
                pass
            try:
                return max(0.0, parsedate_to_datetime(
                    value).timestamp() - self.clock())
            except (TypeError, ValueError):
                pass
        for name in ("x-rate-limit-", "x-ratelimit-", "ratelimit-"):
            try:
                if float(headers.get(name + "remaining") or 0) > 0:
                    continue  # this is not the limit that was hit
                value = float(headers[name + "reset"])
            except (KeyError, TypeError, ValueError):
                continue
            if value > 1e9:  # a date
                value -= self.clock()
            return max(0.0, value)
        return None

    def answered(self, name):
        with self.lock:
            host = self.host(name)
            host.answered = self.clock()
            host.lost = False

    def broken(self, name, tries):
        """Wait after a server error. False if that is not worth it"""
        seconds = (5.0, 20.0, 60.0)[tries] if tries < 3 else None
        with self.lock:
            host = self.host(name)
            if seconds is None or not host.good or \
                    host.outage + seconds > min(
                        OUTAGE_BUDGET, self.patience):
                return False
            host.outage += seconds
        self.emit("wait", url=name, n=int(seconds), msg="server error")
        self.sleep(seconds)
        return True

    def unreachable(self, name, since, tries, probe):
        """Wait for the connection to come back. False to give up"""
        seconds = min(60.0, 5.0 * 2**tries)
        with self.lock:
            host = self.host(name)
            if not host.answered or host.lost:
                return False  # may not exist at all
            if tries and host.answered > since:
                return False  # only this one request fails
            if self.clock() - since + seconds > self.patience:
                host.lost = True
                return False
        if tries >= 3 and probe():
            return False
        self.emit("wait", url=name, n=int(seconds), msg="no connection")
        self.sleep(seconds)
        return True


def can_connect(url, proxies):
    """Tell if a server accepts connections. Never used with a proxy"""
    from requests.utils import select_proxy
    if select_proxy(url, proxies):
        return False
    parts = urlsplit(url)
    try:
        socket.create_connection((parts.hostname, parts.port or (
            443 if parts.scheme == "https" else 80)), 10).close()
    except (OSError, ValueError):
        return False
    return True


class Cookies():
    """Cookies shared by all sessions of a job

    The browser is read by gallery-dla. It sends what has changed there, on
    its own or after being asked.
    """

    def __init__(self, emit, opts, convert):
        self.emit = emit
        self.convert = convert
        self.can_ask = bool(opts.get("can_renew"))
        self.login = opts.get("login_cookie") or ""
        self.site = opts.get("site") or ""
        self.lock = threading.Lock()
        self.asking = threading.Lock()
        self.replies = queue.Queue()
        self.asked = 0
        self.quiet_until = 0.0
        self.changes = []   # everything new since the start, oldest first
        self.jars = []
        self.given = {}     # the last value the browser had
        self.swapped = {}   # old value: new value
        for c in opts.get("cookies") or ():
            self.given[self.key(c)] = c["value"]
        self.lost = False

    def disable(self):
        """Leave alone the cookies of the user's gallery-dl configuration"""
        self.can_ask = False
        self.login = self.site = ""
        self.receive = lambda cookies: None

    @staticmethod
    def key(c):
        return (c["domain"].lstrip("."), c["path"], c["name"])

    def listen(self, pipe):
        """Receive cookies until gallery-dla is gone"""
        for line in pipe:
            try:
                data = json.loads(line)
            except ValueError:
                continue
            self.receive(data.get("cookies") or ())
            if data.get("id"):
                self.replies.put(data["id"])

    def receive(self, cookies):
        with self.lock:
            for c in cookies:
                self.given[self.key(c)] = c["value"]
                self.changes.append(c)

    def adopt(self, jar):
        """Bring a cookie jar up to date. Returns the state it has then"""
        with self.lock:
            seen = getattr(jar, "gdla_seen", None)
            if seen is None:
                seen = jar.gdla_seen = 0
                jar.gdla_login = self._has_login(jar)
                self.jars.append(weakref.ref(jar))
            count = len(self.changes)
            if seen >= count:
                return count
            jar.gdla_seen = count
            changes = self.changes[seen:]
            for c in changes:
                domain, path, name = self.key(c)
                for old in list(jar):
                    if old.name == name and old.path == path and \
                            old.domain.lstrip(".") == domain:
                        if old.value and len(old.value) >= 8 and \
                                old.value != c["value"]:
                            self.swapped.pop(c["value"], None)
                            self.swapped[old.value] = c["value"]
                        try:
                            jar.clear(old.domain, old.path, old.name)
                        except KeyError:
                            pass  # the site was faster
            for cookie in self.convert(changes):
                jar.set_cookie(cookie)
            jar.gdla_login = jar.gdla_login or self._has_login(jar)
            return count

    def _has_login(self, jar):
        return bool(self.login) and any(
            c.name == self.login and c.value and not c.is_expired()
            for c in jar)

    def fix_headers(self, headers):
        """Sites like X want a cookie's value in a header, too"""
        if not headers or not self.swapped:
            return
        with self.lock:
            for name, value in list(headers.items()):
                while value.__class__ is str and value in self.swapped:
                    value = headers[name] = self.swapped[value]

    def renew(self, url, jar, seen):
        """Look for newer cookies after a site refused those in jar

        seen is what adopt() returned before the request. Returns True if
        there are some for this address.
        """
        host = host_of(url)
        with self.asking:
            if not self._news(host, seen):
                if not self.can_ask or time.time() < self.quiet_until:
                    return False
                self._ask(url)
                if not self._news(host, seen):
                    self.quiet_until = time.time() + 30.0
                    return False
        self.adopt(jar)
        return True

    def _news(self, host, seen):
        with self.lock:
            for c in self.changes[seen:]:
                domain = c["domain"].lstrip(".").lower()
                if host == domain or host.endswith("." + domain):
                    return True
        return False

    def _ask(self, url):
        self.asked += 1
        self.emit("refused", id=self.asked, url=url)
        end = time.time() + 60.0
        try:
            while self.replies.get(timeout=max(
                    0.0, end - time.time())) != self.asked:
                pass  # an answer that came too late
        except queue.Empty:
            pass

    def logged_out(self, jar):
        """Tell if the site took away the login, which looks like success"""
        return getattr(jar, "gdla_login", False) and not self._has_login(jar)

    def rotated(self):
        """List the cookies of the site that it has changed meanwhile

        The browser does not know about these, so the next save needs them.
        """
        out = {}
        if self.lost or not self.site:
            return []
        for ref in self.jars:
            for c in ref() or ():
                domain = c.domain.lstrip(".").lower()
                if domain != self.site and \
                        not domain.endswith("." + self.site):
                    continue
                key = (domain, c.path, c.name)
                old = self.given.get(key)
                if not old or not c.value or c.value == old or \
                        c.is_expired() or c.value.strip('"').lower() in (
                            "", "deleted", "expired", "null"):
                    continue
                out[key] = {
                    "name": c.name, "value": c.value, "domain": c.domain,
                    "path": c.path, "secure": bool(c.secure),
                    "expires": int(c.expires or 0)}
        return list(out.values())


class Guard():

    def __init__(self, events, opts, convert):
        self.events = events
        self.limits = Limits(
            events.emit, float(opts.get("patience") or 0.0))
        self.cookies = Cookies(events.emit, opts, convert)
        self.local = threading.local()

    def finish(self):
        """Report what the next save needs to know. Returns a status"""
        if cookies := self.cookies.rotated():
            self.events.emit("rotated", cookies=cookies)
        return 16 if self.cookies.lost else 0

    # network connections

    def send(self, orig):
        from requests.exceptions import ConnectionError, Timeout
        from gallery_dl import util
        limits, local = self.limits, self.local

        def send(adapter, request, stream=False, timeout=None, verify=True,
                 cert=None, proxies=None):
            name = host_of(request.url)
            tries = errors = 0
            since = 0.0
            while True:
                local.started = started = limits.enter(name)
                try:
                    response = orig(
                        adapter, request, stream=stream, timeout=timeout,
                        verify=verify, cert=cert, proxies=proxies)
                except (ConnectionError, Timeout):
                    since = since or limits.clock()
                    if not limits.unreachable(
                            name, since, tries,
                            lambda: can_connect(request.url, proxies)):
                        raise
                    tries += 1
                    continue
                tries, since = 0, 0.0
                limits.answered(name)
                code = response.status_code
                local.status = code
                local.cookies = "Cookie" in request.headers
                if code < 400 or code in (404, 410):
                    limits.succeeded(name, started)
                elif code == 429 and stream or \
                        code == 503 and response.headers.get("Retry-After"):
                    # Without 'stream' it is for a site module, and some of
                    # those have their own way to deal with a 429.
                    if limits.limited(name, started, response):
                        response.close()
                        continue
                elif code in OUTAGE and not util.detect_challenge(response):
                    if limits.broken(name, errors):
                        errors += 1
                        response.close()
                        continue
                return response
        return send

    # requests of site modules

    def handle_429(self, extr, response):
        name = host_of(response.url)
        return self.limits.limited(
            name, getattr(self.local, "started", 0.0), response)

    def request(self, orig):
        from gallery_dl.exception import HttpError
        limits, cookies, local = self.limits, self.cookies, self.local

        def request(extr, url, *args, **kwargs):
            session = kwargs.get("session") or extr.session
            renewals = 0
            while True:
                jar = session.cookies
                seen = cookies.adopt(jar)
                cookies.fix_headers(kwargs.get("headers"))
                cookies.fix_headers(session.headers)
                status = extr.status
                error = None
                try:
                    response = orig(extr, url, *args, **kwargs)
                except HttpError as exc:
                    error, response = exc, exc.response
                    if response is None:
                        raise
                problem = self.problem(
                    url, response, kwargs.get("stream"), jar)
                if problem == "limit":
                    if limits.limited(
                            host_of(response.url),
                            getattr(local, "started", 0.0), response):
                        extr.status = status
                        continue
                elif problem and renewals < 3:
                    if cookies.renew(url, jar, seen):
                        renewals += 1
                        extr.status = status
                        continue
                    if problem == "logged out":
                        # what follows is only what everyone can see
                        jar.gdla_login = False
                        cookies.lost = True
                        extr.log.warning(
                            "%s ended the login session", cookies.site)
                if error is not None:
                    raise error
                return response
        return request

    def problem(self, url, response, stream, jar):
        """Tell what is wrong with an answer, if anything"""
        code = getattr(response, "status_code", None) or 0
        if code in (400, 401, 403) and not stream:
            body = response.content
            if (len(body) < 4096 or "json" in response.headers.get(
                    "Content-Type", "")) and LIMIT_TEXT.search(body[:65536]):
                return "limit"
        if code in (401, 403):
            return "refused"
        if getattr(response, "history", None) and \
                LOGIN_PATH.search(urlsplit(response.url).path) and \
                not LOGIN_PATH.search(urlsplit(url).path):
            return "refused"
        if code and self.cookies.logged_out(jar):
            return "logged out"
        return ""

    # media files

    def download(self, orig):
        cookies, local = self.cookies, self.local

        def download(downloader, url, pathfmt):
            jar = downloader.session.cookies
            headers = pathfmt.kwdict.get("_http_headers")
            seen = cookies.adopt(jar)
            cookies.fix_headers(headers)
            local.status = 0
            done = orig(downloader, url, pathfmt)
            if done or local.status not in (401, 403) or \
                    not local.cookies or not cookies.renew(url, jar, seen):
                return done
            cookies.fix_headers(headers)
            return orig(downloader, url, pathfmt)
        return download

    # yt-dlp, which has its own connections

    def protect(self, ydl):
        from gallery_dl.exception import ControlException
        limits, cookies = self.limits, self.cookies
        said = []

        def listen(report):
            def wrapper(message, *args, **kwargs):
                said.append(str(message))
                return report(message, *args, **kwargs)
            return wrapper

        def wrap(extract):
            def wrapper(url, *args, **kwargs):
                name = "yt-dlp:" + host_of(url)
                while True:
                    seen = cookies.adopt(ydl.cookiejar)
                    started = limits.enter(name)
                    heard = len(said)
                    result = error = None
                    try:
                        result = extract(url, *args, **kwargs)
                    except ControlException:
                        raise
                    except Exception as exc:
                        error = exc
                        said.append(str(exc))
                    text = "\n".join(said[heard:])
                    if result:
                        limits.succeeded(name, started)
                        if "no longer valid" not in text:
                            return result
                    elif VIDEO_LIMIT.search(text):
                        # ask for less from now on, as yt-dlp recommends
                        ydl.params["sleep_interval_requests"] = 1.0
                        if limits.limited(name, started, least=(
                                600.0 if "hour" in text else 0.0)):
                            continue
                    if VIDEO_LOGIN.search(text) and \
                            cookies.renew(url, ydl.cookiejar, seen):
                        continue
                    if error is not None:
                        raise error
                    return result
            return wrapper

        ydl.report_error = listen(ydl.report_error)
        ydl.report_warning = listen(ydl.report_warning)
        for name in ("extract_info", "_YoutubeDL__extract_info"):
            setattr(ydl, name, wrap(getattr(ydl, name)))
        return ydl


def pause(n):
    """Seconds between yt-dlp's tries. It does not wait at all by itself"""
    return min(60.0, 2.0**n)


def video_options():
    return {"retry_sleep_functions": {
        "http": pause, "fragment": pause, "extractor": pause}}


def install(guard):
    """Put a guard between gallery-dl and the network"""
    from gallery_dl import ytdl
    from gallery_dl.downloader import http
    from gallery_dl.extractor import common

    adapter = common.RequestsAdapter
    adapter.send = guard.send(adapter.send)

    extr = common.Extractor
    extr.request = guard.request(extr.request)
    extr._handle_429 = lambda self, response: guard.handle_429(self, response)
    init_cookies = extr._init_cookies

    def init_newest(self):
        init_cookies(self)
        guard.cookies.adopt(self.cookies)
    extr._init_cookies = init_newest

    http.HttpDownloader.download = guard.download(
        http.HttpDownloader.download)
    construct = ytdl.construct_YoutubeDL

    def construct_guarded(*args, **kwargs):
        return guard.protect(construct(*args, **kwargs))
    ytdl.construct_YoutubeDL = construct_guarded
