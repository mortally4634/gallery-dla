# -*- coding: utf-8 -*-

# This program is free software; you can redistribute it and/or modify
# it under the terms of the GNU General Public License version 2 as
# published by the Free Software Foundation.

"""Site modules and tuning that gallery-dl itself does not have"""

MODULES = ("lemmy",)

# Options for keeping whole posts instead of only their media. A user's own
# gallery-dl configuration takes precedence.
DEFAULTS = {
    "twitter"  : {"text-tweets": True, "quoted": True, "cards": True},
    "nitter"   : {"quoted": True},
    "bluesky"  : {"quoted": True, "metadata": "facets"},
    "mastodon" : {"text-posts": True, "cards": True},
    "misskey"  : {"text-posts": True},
    "tumblr"   : {"inline": True},
    "weibo"    : {"text": True, "movies": True},
    "facebook" : {"author-followups": True},
    "instagram": {"metadata": True},
    "tiktok"   : {"photos": True, "audio": True},
}

# extra options when replies were asked for
REPLIES = {
    "twitter"  : {"conversations": "accessible", "replies": True},
    "bluesky"  : {"depth": "50"},
    "facebook" : {"author-followups": True},
}

LINKS = {
    "twitter": "https://x.com/{author[name]}/status/{tweet_id}",
    "bluesky": "https://bsky.app/profile/{author[handle]}/post/{post_id}",
    "tiktok" : "https://www.tiktok.com/@{user}/video/{id}",
    "reddit" : "https://www.reddit.com{permalink}",
}

AUTHOR = ("author", "user", "owner", "artist", "account", "creator",
          "uploader", "channel", "fullname", "username", "blog_name")
NAME = ("nick", "displayName", "display_name", "full_name", "fullname",
        "nickname", "title", "name", "username")
HANDLE = ("handle", "acct", "uniqueId", "screen_name", "username", "name")
TEXT = ("content", "selftext", "body", "text_raw", "text", "caption",
        "description", "desc", "summary")
STATS = {
    "likes"  : ("favorite_count", "likeCount", "favourites_count", "likes",
                "like_count", "reactions", "note_count", "attitudes_count",
                "score"),
    "reposts": ("retweet_count", "repostCount", "reblogs_count", "shares",
                "share_count", "reposts_count"),
    "replies": ("reply_count", "replyCount", "replies_count", "comments",
                "comment_count", "num_comments", "comments_count"),
    "views"  : ("view_count", "views", "play_count"),
}


def _first(data, keys, types=str):
    for key in keys:
        value = data.get(key)
        if value and isinstance(value, types) and value is not True:
            return value
    return None


def describe(category, kwdict):
    """Reduce a site's post data to what the offline view shows"""
    post = {}
    for key in AUTHOR:
        value = kwdict.get(key)
        if isinstance(value, dict):
            post["author"] = _first(value, NAME)
            post["handle"] = _first(value, HANDLE)
        elif isinstance(value, (list, tuple)):
            post["author"] = ", ".join(v for v in value if isinstance(v, str))
        elif isinstance(value, str):
            post["author"] = value
        if post.get("author"):
            break
    post["title"] = _first(kwdict, ("title", "gallery_title", "manga"))
    post["text"] = _first(kwdict, TEXT)
    if date := kwdict.get("date"):
        post["date"] = str(date)

    try:
        post["link"] = LINKS[category].format_map(kwdict)
    except Exception:
        post["link"] = next((
            v for v in (kwdict.get(k) for k in (
                "post_url", "permalink_url", "webpage_url", "ap_id", "url"))
            if isinstance(v, str) and v.startswith("http")), None)
    for name, keys in STATS.items():
        value = _first(kwdict, keys, int)
        if value:
            post.setdefault("stats", {})[name] = value
    return {k: v for k, v in post.items() if v}
