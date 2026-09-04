#!/usr/bin/env python3
"""Project the Antigravity Secret Service item to a file.

Looks up the already-authorized item (service=gemini, username=antigravity)
on the current user session bus and writes its body to argv[1] with mode 0600.
Never prints the secret. Exit 2 if the item is absent.
"""
from __future__ import annotations

import os
import stat
import sys


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: antigravity-project-secret.py <destination>", file=sys.stderr)
        return 2
    dest = sys.argv[1]
    if not dest:
        return 2

    uid = os.getuid()
    os.environ.setdefault("DBUS_SESSION_BUS_ADDRESS", f"unix:path=/run/user/{uid}/bus")

    import dbus

    bus = dbus.SessionBus()
    svc = bus.get_object("org.freedesktop.secrets", "/org/freedesktop/secrets")
    iface = dbus.Interface(svc, "org.freedesktop.Secret.Service")
    _, session = iface.OpenSession("plain", dbus.String(""))
    props = dbus.Interface(svc, "org.freedesktop.DBus.Properties")
    collections = props.Get("org.freedesktop.Secret.Service", "Collections")

    item_path = None
    for collection_path in collections:
        collection = bus.get_object("org.freedesktop.secrets", str(collection_path))
        collection_props = dbus.Interface(collection, "org.freedesktop.DBus.Properties")
        try:
            items = list(collection_props.Get("org.freedesktop.Secret.Collection", "Items"))
        except dbus.DBusException:
            continue
        for path in items:
            try:
                item = bus.get_object("org.freedesktop.secrets", str(path))
                item_props = dbus.Interface(item, "org.freedesktop.DBus.Properties")
                attrs = {
                    str(key): str(value)
                    for key, value in dict(
                        item_props.Get("org.freedesktop.Secret.Item", "Attributes")
                    ).items()
                }
            except dbus.DBusException:
                continue
            if attrs.get("service") == "gemini" and attrs.get("username") == "antigravity":
                item_path = str(path)
                break
        if item_path:
            break

    if item_path is None:
        print("antigravity secret item is absent", file=sys.stderr)
        return 2

    item = bus.get_object("org.freedesktop.secrets", item_path)
    item_iface = dbus.Interface(item, "org.freedesktop.Secret.Item")
    secret = item_iface.GetSecret(session)
    body = bytes(secret[2])
    if not body:
        print("antigravity secret item is empty", file=sys.stderr)
        return 2

    flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
    fd = os.open(dest, flags, stat.S_IRUSR | stat.S_IWUSR)
    try:
        view = memoryview(body)
        while view:
            view = view[os.write(fd, view) :]
    finally:
        os.close(fd)
    os.chmod(dest, stat.S_IRUSR | stat.S_IWUSR)
    return 0


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except Exception as exc:  # noqa: BLE001 - keep host diagnostics secret-free
        print(f"antigravity secret projection failed: {type(exc).__name__}", file=sys.stderr)
        raise SystemExit(1)
