#!/usr/bin/env python3
"""Minimal UPnP AVTransport client for the benchmark: dlna.py HOST play URL | stop | state"""
import re, socket, sys, time, urllib.request
from urllib.parse import urljoin
from xml.sax.saxutils import escape

HOST = sys.argv[1]


def locate():
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.settimeout(3)
    s.sendto(b"M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\n"
             b"MX: 2\r\nST: urn:schemas-upnp-org:device:MediaRenderer:1\r\n\r\n", ("239.255.255.250", 1900))
    end = time.time() + 4
    while time.time() < end:
        try:
            data, addr = s.recvfrom(4096)
        except socket.timeout:
            break
        m = re.search(rb"(?i)location:\s*(\S+)", data)
        if addr[0] == HOST and m:
            return m.group(1).decode()
    sys.exit("renderer not found")


def avtransport(loc):
    desc = urllib.request.urlopen(loc, timeout=5).read().decode()
    for svc in re.findall(r"<service>(.*?)</service>", desc, re.S):
        t = re.search(r"<serviceType>(.*?)</serviceType>", svc).group(1)
        if ":AVTransport:" in t:
            return t, urljoin(loc, re.search(r"<controlURL>(.*?)</controlURL>", svc).group(1))
    sys.exit("no AVTransport")


def soap(svc, action, args):
    t, url = svc
    body = "".join(f"<{k}>{escape(str(v))}</{k}>" for k, v in args)
    env = ('<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" '
           's:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>'
           f'<u:{action} xmlns:u="{t}">{body}</u:{action}></s:Body></s:Envelope>')
    req = urllib.request.Request(url, env.encode(), {"Content-Type": 'text/xml; charset="utf-8"',
                                                     "SOAPACTION": f'"{t}#{action}"'})
    t0 = time.monotonic()
    r = urllib.request.urlopen(req, timeout=15).read().decode()
    return r, (time.monotonic() - t0) * 1000


av = avtransport(locate())
cmd = sys.argv[2]
if cmd == "play":
    _, a = soap(av, "SetAVTransportURI", [("InstanceID", 0), ("CurrentURI", sys.argv[3]), ("CurrentURIMetaData", "")])
    _, b = soap(av, "Play", [("InstanceID", 0), ("Speed", 1)])
    print(f"setUri_ms={a:.0f} play_ms={b:.0f}")
elif cmd == "stop":
    print(f"stop_ms={soap(av, 'Stop', [('InstanceID', 0)])[1]:.0f}")
elif cmd == "state":
    r, a = soap(av, "GetTransportInfo", [("InstanceID", 0)])
    print(re.search(r"<CurrentTransportState>(.*?)<", r).group(1), f"{a:.0f}ms")
