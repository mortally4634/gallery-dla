# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Adapter between gallery-dla and gallery-dl

gdla_engine.py media            read one JSON job from stdin, download media,
                                report progress as JSON lines on stdout
gdla_engine.py cookies BROWSER  print a browser's cookies as JSON
gdla_engine.py flags            print gallery-dl's option table as JSON
gdla_engine.py compile          precompile all modules
gdla_engine.py raw ARGS...      run plain gallery-dl
"""

import os
import sys
import json
import copy
import types
import hashlib
import threading
import weakref

# isolated mode (-I) ignores PYTHONPATH and the script's own folder
sys.path[:0] = [
    os.path.dirname(os.path.abspath(__file__)),
    *filter(None, os.environ.get("GDLA_LIB", "").split(os.pathsep)),
]


class Events():
    """Thread-safe JSON lines writer on the original stdout"""

    def __init__(self):
        self.fp = os.fdopen(os.dup(1), "w", encoding="utf-8", newline="\n")
        self.lock = threading.Lock()
        # anything else that prints must not corrupt the event stream
        os.dup2(2, 1)

    def emit(self, type, **data):
        data["t"] = type
        line = json.dumps(data, ensure_ascii=True, default=str) + "\n"
        with self.lock:
            self.fp.write(line)
            self.fp.flush()


class LogStream():
    """File-like object turning log output into events"""

    def __init__(self, events):
        self.events = events

    def write(self, text):
        if text := text.strip():
            self.events.emit("log", msg=text)

    def flush(self):
        pass


def refuse_direct_dns():
    """Make hostname lookups impossible, so nothing can bypass Tor"""
    import socket
    orig = socket.getaddrinfo

    def getaddrinfo(host, *args, **kwargs):
        name = host.decode() if isinstance(host, bytes) else host
        if name not in ("127.0.0.1", "::1", "localhost"):
            raise socket.gaierror(
                socket.EAI_NONAME, "direct connection blocked (Tor mode)")
        return orig(host, *args, **kwargs)
    socket.getaddrinfo = getaddrinfo

    def blocked(*args, **kwargs):
        raise socket.gaierror(
            socket.EAI_NONAME, "direct connection blocked (Tor mode)")
    socket.gethostbyname = socket.gethostbyname_ex = blocked


def take_stdin():
    """Return what gallery-dla sends, and nothing for everyone else"""
    pipe = os.fdopen(os.dup(0), "rb")
    null = os.open(os.devnull, os.O_RDONLY)
    os.dup2(null, 0)  # helpers like ffmpeg must not wait for input
    os.close(null)
    return pipe


def exit_with_parent(pipe, listen):
    """Stop when gallery-dla is gone, e.g. because its window was closed

    It keeps our stdin open for as long as it runs, to send new cookies.
    """
    def wait():
        try:
            listen(pipe)
        finally:
            os._exit(1)
    threading.Thread(target=wait, daemon=True).start()


def widen_pools(size):
    """Keep one connection per download thread instead of at most 10"""
    from gallery_dl.extractor import common
    orig = common.RequestsAdapter.init_poolmanager

    def init_poolmanager(self, connections, maxsize, *args, **kwargs):
        return orig(self, connections, max(maxsize, size), *args, **kwargs)
    common.RequestsAdapter.init_poolmanager = init_poolmanager


def to_cookies(items):
    from http.cookiejar import Cookie
    return [
        Cookie(0, c["name"], c["value"], None, False,
               c["domain"], bool(c["domain"]), c["domain"].startswith("."),
               c["path"], True, c["secure"], c["expires"] or None,
               False, None, None, {})
        for c in items
    ]


def make_job_class(events, job_opts, guard):
    from concurrent.futures import ThreadPoolExecutor
    import gdla_guard
    import gdla_sites
    from gallery_dl import \
        job, config, extractor, formatter, exception, util

    SAFE_HOOKS = {"MetadataPP", "MtimePP", "HashPP"}
    threads = max(1, int(job_opts.get("threads") or 4))
    store = job_opts.get("store")
    proxy = job_opts.get("proxy")
    tor = job_opts.get("tor")
    metadata = job_opts.get("metadata")
    names = job_opts.get("names")
    stop_after = int(job_opts.get("stop_after") or 0)
    local = threading.local()

    def animation(kwdict):
        """Which frame of a Pixiv animation a file is, -1 for a .zip"""
        frames = kwdict.get("_ugoira_frame_data")
        if not frames:
            return {}
        index = kwdict.get("_ugoira_frame_index")
        data = {"frame": -1 if index is None else index}
        if not index:
            data["frames"] = [{"file": f["file"], "delay": f["delay"]}
                              for f in frames]
        return {"animation": data}

    class Out():
        """Receives a download's progress from gallery-dl"""

        def __init__(self, id, url, key, pathfmt, post):
            self.id, self.url, self.key, self.post = id, url, key, post
            self.pathfmt = pathfmt

        def start(self, path):
            events.emit("start", id=self.id, path=path, url=self.url)

        def progress(self, total, done, rate):
            events.emit("progress", id=self.id, n=done)

        def success(self, path):
            self._file(False)

        def skip(self, path):
            if getattr(self.pathfmt, "gdla_linked", False):
                self._file(True)
            else:
                events.emit("skip", id=self.id, path=path)

        def _file(self, linked):
            path = self.pathfmt.realpath
            try:
                size = os.stat(path).st_size
            except OSError:
                size = 0  # moved or removed by a postprocessor
            if metadata:
                self._metadata()
            events.emit(
                "file", id=self.id, path=path, url=self.url, key=self.key,
                size=size, linked=linked, post_id=self.post,
                **animation(self.pathfmt.kwdict))

        def _metadata(self):
            """Write what the site says about this file

            gallery-dl's own option leaves out reused files.
            """
            path = self.pathfmt.path
            rel = os.path.relpath(path, job_opts["dir"])
            if rel.startswith(os.pardir):
                rel = os.path.basename(path)
            dest = os.path.abspath(os.path.join(metadata, rel + ".json"))
            if util.WINDOWS and not dest.startswith("\\\\"):
                dest = "\\\\?\\" + dest
            try:
                os.makedirs(os.path.dirname(dest), exist_ok=True)
                with open(dest + ".part", "w", encoding="utf-8") as fp:
                    json.dump(util.filter_dict(self.pathfmt.kwdict), fp,
                              ensure_ascii=False, indent=4, default=str)
                    fp.write("\n")
                os.replace(dest + ".part", dest)
            except (OSError, ValueError, TypeError) as exc:
                events.emit("log", msg="[metadata][warning] "
                            f"{exc.__class__.__name__}: {exc}")

    class Shared():
        """State common to a job and its children"""

        def __init__(self):
            self.pool = ThreadPoolExecutor(threads)
            self.slots = threading.Semaphore(threads * 3)
            self.lock = threading.Lock()
            self.noext = threading.Lock()
            self.claimed = {}
            self.futures = []
            self.status = 0
            self.error = None
            self.count = 0
            self.posts = 0

        def drain(self):
            futures, self.futures = self.futures, []
            for f in futures:
                f.result()
            if self.error is not None:
                error, self.error = self.error, None
                raise error

    class ArchiveJob(job.DownloadJob):

        def __init__(self, url, parent=None):
            job.DownloadJob.__init__(self, url, parent)
            extr = self.extractor
            self.root = parent is None
            self.attached = (
                parent is not None and parent.post and
                parent.extractor.category != extr.category)
            self.post = parent.post if self.attached else 0
            self.shared = Shared() if self.root else parent.shared
            self.keygen = None
            self.files_seen = self.files_new = self.known_posts = 0

            overrides = {"base-directory": job_opts["dir"]}
            if not job_opts.get("user_archive"):
                # an existing download archive would leave gaps in this save
                overrides["archive"] = None
            if proxy:
                overrides["proxy"] = proxy
                overrides["proxy-env"] = False
            config_orig = extr.config

            def config_archive(key, default=None):
                if key in overrides:
                    return overrides[key]
                value = config_orig(key, default)
                if key == "directory" and value is None:
                    return ()  # no folders for the site, its users, ...
                if key == "filename" and value is None and names == "original":
                    # the site's own pattern if there is no such name
                    return {"_original_name":
                            "{_original_name[b:180]}.{extension}"}
                return value
            extr.config = config_archive

            if self.root:
                events.emit("extractor", category=extr.category,
                            subcategory=extr.subcategory)

        def initialize(self, kwdict=None):
            job.DownloadJob.initialize(self, kwdict)
            extr = self.extractor
            try:
                self.keygen = formatter.parse(
                    extr.category + extr.archive_fmt).format_map
            except Exception:
                pass
            self.parallel = (
                threads > 1 and
                self.archive is None and
                self.sleep is None and
                extr.config("skip", True) is True and
                all(getattr(getattr(cb, "__self__", None), "__class__",
                            type).__name__ in SAFE_HOOKS
                    for cbs in (self.hooks.values() if self.hooks else ())
                    for cb in cbs)
            )

        def handle_directory(self, kwdict):
            if stop_after:
                self._check_known()
            job.DownloadJob.handle_directory(self, kwdict)
            if self.attached:
                return  # files of a site linked from a post belong to it
            with self.shared.lock:
                self.shared.posts += 1
                self.post = self.shared.posts
            category = self.extractor.category
            events.emit(
                "post", id=self.post, post=gdla_sites.describe(
                    category, kwdict),
                data=util.filter_dict(kwdict))

        def _check_known(self):
            """Stop once enough posts in a row are in an earlier save

            Posts without files say nothing either way.
            """
            if self.files_seen:
                self.known_posts = (
                    0 if self.files_new else self.known_posts + 1)
                self.files_seen = self.files_new = 0
                if self.known_posts >= stop_after:
                    events.emit("stopped", n=self.known_posts)
                    raise exception.StopExtraction()

        def handle_url(self, url, kwdict):
            shared = self.shared
            if shared.error is not None:
                shared.drain()

            with shared.lock:
                shared.count += 1
                id = shared.count
            kwdict = kwdict.copy()
            key = None
            if self.keygen is not None:
                try:
                    key = self.keygen(kwdict)
                except Exception:
                    pass
            if stop_after:
                self.files_seen += 1
                if key is None or not known_object(key):
                    self.files_new += 1
            # yt-dlp's files only have the names of streams
            kwdict["_original_name"] = "" if url.startswith("ytdl:") else \
                str(kwdict.get("filename") or "").strip()
            pathfmt = self._clone_pathfmt(kwdict, key, url)

            # gallery-dl's own download logic runs on a per-file copy
            worker = copy.copy(self)
            worker.pathfmt = pathfmt
            worker.status = 0
            worker.out = Out(id, url, key, pathfmt, self.post)

            if not self.parallel:
                worker.downloaders = {}
                try:
                    job.DownloadJob.handle_url(worker, url, kwdict)
                finally:
                    self._skipcnt = worker._skipcnt
                    self._finish(worker, id, url)
                return

            # gallery-dl creates folders on demand, which races across threads
            os.makedirs(pathfmt.realdirectory, exist_ok=True)
            shared.slots.acquire()
            try:
                shared.futures.append(
                    shared.pool.submit(self._task, worker, id, url, kwdict))
            except BaseException:
                shared.slots.release()
                raise

        def _task(self, worker, id, url, kwdict):
            shared = self.shared
            try:
                try:
                    cache = local.downloaders
                except AttributeError:
                    cache = local.downloaders = weakref.WeakKeyDictionary()
                worker.downloaders = cache.setdefault(self.extractor, {})
                for d in worker.downloaders.values():
                    if d is not None:
                        d.out = worker.out
                if kwdict.get("extension"):
                    job.DownloadJob.handle_url(worker, url, kwdict)
                else:
                    # final name unknown until the response arrives
                    with shared.noext:
                        job.DownloadJob.handle_url(worker, url, kwdict)
            except exception.ControlException:
                pass
            except BaseException as exc:
                worker.status |= 4
                if isinstance(exc, OSError) and exc.errno == 28:
                    shared.error = exc
                else:
                    self.log.error("%s: %s", exc.__class__.__name__, exc)
            finally:
                self._finish(worker, id, url)
                shared.slots.release()

        def _finish(self, worker, id, url):
            if worker.status:
                with self.shared.lock:
                    self.shared.status |= worker.status
                    self.shared.claimed = {
                        p: o for p, o in self.shared.claimed.items()
                        if o is not worker.pathfmt}
                events.emit("fail", id=id, url=url, post_id=self.post)

        def _clone_pathfmt(self, kwdict, key, url):
            orig = self.pathfmt
            clone = copy.copy(orig)
            for name, value in vars(orig).items():
                if getattr(value, "__self__", None) is orig:
                    setattr(clone, name,
                            types.MethodType(value.__func__, clone))
            clone.kwdict = kwdict
            exists = clone.exists
            shared = self.shared

            clone.gdla_item = item = key or url

            def check():
                if clone.extension:
                    num = 1
                    while True:
                        # some systems do not tell a.jpg from A.jpg
                        path = clone.realpath.casefold()
                        with shared.lock:
                            owner = shared.claimed.setdefault(path, clone)
                        if owner is clone:
                            break
                        if owner.gdla_item == item:
                            return True
                        # another file with the same name
                        num += 1
                        if clone.temppath == clone.realpath:
                            clone.temppath = ""  # nothing written yet
                        clone.prefix = f"{num}."
                        clone.set_extension(clone.extension)
                        clone.build_path()
                    if key is not None and link_known(key, clone):
                        clone.gdla_linked = True
                        return True
                return exists()
            if (skip := self.extractor.config("skip", True)) and \
                    skip != "enumerate":
                clone.exists = check
            return clone

        def get_downloader(self, scheme):
            downloader = job.DownloadJob.get_downloader(self, scheme)
            if downloader is not None and proxy:
                downloader.proxies = self.extractor._proxies
            return downloader

        def handle_finalize(self):
            if self.root or self.extractor.finalize is not None:
                self.shared.drain()
            if self.root:
                self.shared.pool.shutdown()
                self.status |= self.shared.status
            job.DownloadJob.handle_finalize(self)

    def known_object(key):
        """Return the stored file of an item from an earlier save"""
        if not store or job_opts.get("refetch"):
            return None
        digest = hashlib.sha256(key.encode()).hexdigest()
        try:
            with open(os.path.join(
                    store, "media", digest[:2], digest)) as fp:
                sha = json.load(fp)["sha256"]
        except (OSError, ValueError, KeyError):
            return None
        path = os.path.join(store, "objects", sha[:2], sha)
        return path if os.path.exists(path) else None

    def link_known(key, pathfmt):
        """Reuse a file downloaded for an earlier save"""
        if (path := known_object(key)) is None:
            return False
        try:
            os.makedirs(pathfmt.realdirectory, exist_ok=True)
            os.link(path, pathfmt.realpath)
            return True
        except OSError:
            return False

    def run_job(url):
        extr = extractor.find(url)
        if extr is None or extr.category in (job_opts.get("ignore") or ()):
            events.emit("none")
            raise exception.StopExtraction()

        gdla_sites.tune(extr, job_opts)

        video = gdla_guard.video_options()
        if js := job_opts.get("js"):
            video["js_runtimes"] = {
                name: {"path": path} for name, path in js.items()}
        for path in (("extractor", "ytdl"), ("downloader", "ytdl")):
            if config.get(path, "raw-options") is None:
                config.set(path, "raw-options", video)

        if login := job_opts.get("login"):
            for key in ("username", "password"):
                if not config.get(("extractor", extr.category), key):
                    config.set(("extractor", extr.category), key, login[key])
        elif config.get(("extractor",), "username") is None and tor:
            config.setg("netrc", False)

        if (cookies := job_opts.get("cookies")) is not None:
            configured = config.interpolate(
                ("extractor", extr.category), "cookies")
            if tor or not configured:
                from gallery_dl.extractor import common
                spec = ("gallery-dla",)
                common.CACHE_COOKIES[spec] = to_cookies(cookies)
                for path in (("extractor",), ("extractor", extr.category)):
                    config.set(path, "cookies", list(spec))
                    config.set(path, "cookies-select", None)
            else:
                guard.cookies.disable()
        return ArchiveJob(extr)

    return run_job


def preload(extractor):
    """Import site modules without registering them

    Modules that look at the configuration while being imported have to
    wait until gallery-dl has loaded it.
    """
    from importlib.util import find_spec
    for name in extractor.modules:
        name = "gallery_dl.extractor." + name
        try:
            with open(find_spec(name).origin, "rb") as fp:
                source = fp.read()
        except Exception:
            continue
        if b"BaseExtractor" in source or b"import config" in source or \
                b", config" in source:
            continue
        __import__(name)


def main_media():
    events = Events()

    # do the slow part before the job arrives
    import gallery_dl
    from gallery_dl import option, output, extractor
    import requests.adapters  # noqa: F401
    preload(extractor)
    import gdla_guard
    import gdla_sites
    gdla_sites.patch()
    for name in gdla_sites.MODULES:
        extractor.add_module(
            __import__("gdla_sites." + name, fromlist=("_",)))
    from gallery_dl import job  # noqa: F401
    from gallery_dl.downloader import http  # noqa: F401

    pipe = take_stdin()
    line = pipe.readline()
    if not line.strip():
        return 0
    opts = json.loads(line)
    guard = gdla_guard.Guard(events, opts, to_cookies)
    gdla_guard.install(guard)
    exit_with_parent(pipe, guard.cookies.listen)
    widen_pools(int(opts.get("threads") or 4) + 2)
    if opts.get("tor"):
        refuse_direct_dns()

    run_job = make_job_class(events, opts, guard)
    build_parser = option.build_parser
    initialize_logging = output.initialize_logging

    def build_parser_archive():
        parser = build_parser()
        parser.set_defaults(jobtype=run_job)
        return parser

    def initialize_logging_events(loglevel):
        import logging
        log = initialize_logging(loglevel)
        logging.getLogger().handlers[0].setStream(LogStream(events))
        return log

    # gallery-dl calls 'jobtype.__name__' when logging
    option.build_parser = build_parser_archive
    output.initialize_logging = initialize_logging_events

    sys.argv = ["gallery-dl", *(opts.get("args") or ()), "--no-colors",
                "-o", "downloader.progress=0.4"]
    if opts.get("cache"):
        sys.argv += ["--cache-file", opts["cache"]]
    sys.argv += ["--", opts["url"]]
    status = 1
    try:
        status = gallery_dl.main()
    except SystemExit as exc:
        status = exc.code if isinstance(exc.code, int) else 1
    finally:
        status = (status or 0) | guard.finish()
        events.emit("done", status=status)
    return 0


# Flatpak folders gallery-dl does not look into
FLATPAK = {
    "librewolf": ("io.gitlab.librewolf-community/.librewolf",
                  "io.gitlab.librewolf-community/config/librewolf"),
    "zen"      : ("app.zen_browser.zen/.zen",),
    "floorp"   : ("one.ablaze.floorp/.floorp",),
}


def add_flatpak(cookies):
    orig = cookies._firefox_browser_directory

    def directories(browser):
        dirs = orig(browser)
        if isinstance(dirs, tuple):
            dirs += tuple(os.path.expanduser("~/.var/app/" + path)
                          for path in FLATPAK.get(browser, ()))
        return dirs
    cookies._firefox_browser_directory = directories


def read_newest(cookies):
    """Include what a running browser has not merged into its database yet

    Firefox and its relatives write new cookies to a second file first.
    gallery-dl does not look at it and would miss a recent login.
    """
    import shutil
    import sqlite3
    import tempfile
    connect = cookies.DatabaseConnection.__enter__

    def state(path):
        out = []
        for name in (path, path + "-wal"):
            try:
                st = os.stat(name)
                out.append((st.st_size, st.st_mtime_ns))
            except OSError:
                out.append(None)
        return out

    def enter(self):
        before = state(self.path)
        if not before[1] or not before[1][0]:
            return connect(self)
        try:
            self.directory = tempfile.TemporaryDirectory(
                prefix="gallery-dla-")
            copy = os.path.join(self.directory.name, "copy.sqlite")
            for _ in range(5):
                shutil.copyfile(self.path, copy)
                shutil.copyfile(self.path + "-wal", copy + "-wal")
                after = state(self.path)
                if before == after:
                    break
                before = after
            self.database = sqlite3.connect(
                copy, isolation_level=None, check_same_thread=False)
            self.database.execute("SELECT 1 FROM sqlite_master").fetchone()
            return self.database
        except (OSError, sqlite3.Error):
            if self.database:
                self.database.close()
                self.database = None
            if self.directory:
                self.directory.cleanup()
                self.directory = None
            return connect(self)

    find = cookies._find_most_recently_used_file

    def find_newest(roots, filename):
        if filename != "cookies.sqlite":
            return find(roots, filename)
        roots = (roots,) if isinstance(roots, str) else roots
        paths = []
        for root in roots:
            path = os.path.join(root, filename)
            if os.path.exists(path):
                return path
            paths += [os.path.join(folder, filename)
                      for folder, _, files in os.walk(root)
                      if filename in files]
        return max(paths, default=None, key=lambda path: max(
            s[1] for s in state(path) + [(0, 0)] if s))

    cookies.DatabaseConnection.__enter__ = enter
    cookies._find_most_recently_used_file = find_newest


def main_cookies(browser):
    from gallery_dl import cookies as browser_cookies
    from gallery_dl.cookies import load_cookies
    import logging
    add_flatpak(browser_cookies)
    read_newest(browser_cookies)
    logging.disable(logging.ERROR)
    browser, _, profile = browser.partition(":")
    try:
        cookies = load_cookies((browser, profile or None, None, None, None))
    except Exception as exc:
        json.dump({"error": f"{exc.__class__.__name__}: {exc}"}, sys.stdout)
        return 0
    json.dump({"cookies": [
        {"name": c.name, "value": c.value, "domain": c.domain,
         "path": c.path, "secure": bool(c.secure),
         "expires": int(c.expires or 0)}
        for c in cookies if c.value is not None
    ]}, sys.stdout)
    return 0


def main_flags():
    from gallery_dl import option
    json.dump({
        name: action.nargs != 0
        for action in option.build_parser()._actions
        for name in action.option_strings
    }, sys.stdout, indent=1, sort_keys=True)
    return 0


def main_compile():
    import compileall
    from py_compile import PycInvalidationMode
    stdlib = os.path.dirname(os.__file__)
    for path in {os.path.dirname(os.path.abspath(__file__)), stdlib,
                 *filter(None, os.environ.get(
                     "GDLA_LIB", "").split(os.pathsep))}:
        # files never change in place, so there is no need to check them
        compileall.compile_dir(
            path, quiet=2, workers=0,
            invalidation_mode=PycInvalidationMode.UNCHECKED_HASH)
    return 0


def main_raw(args):
    import gallery_dl
    sys.argv = ["gallery-dl", *args]
    return gallery_dl.main()


def main():
    mode = sys.argv[1]
    if mode == "media":
        return main_media()
    if mode == "convert":
        import gdla_convert
        return gdla_convert.main(Events())
    if mode == "cookies":
        return main_cookies(sys.argv[2])
    if mode == "flags":
        return main_flags()
    if mode == "compile":
        return main_compile()
    if mode == "raw":
        return main_raw(sys.argv[2:])
    return 2


if __name__ == "__main__":
    sys.exit(main())
