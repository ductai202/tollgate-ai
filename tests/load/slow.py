"""Clients that read a long answer slowly. run.py starts this in a container next to the gateway:
through a port of Docker Desktop, Docker itself would read the answer, and no client would be slow.

Environment: KEY, CLIENTS, SECONDS, and SPEED, which is how many bytes each client reads in a second.
"""

import json, os, socket, time

clients, seconds, speed = (int(os.environ[name]) for name in ("CLIENTS", "SECONDS", "SPEED"))
script = 'fake:{"text":"%s","repeat":20000}' % ("x" * 1000)  # 20 MB, more than all buffers on the way
body = json.dumps({"model": "chat", "stream": True, "messages": [{"role": "user", "content": script}]}).encode()
head = f"POST /v1/chat/completions HTTP/1.1\r\nHost: load\r\nAuthorization: Bearer {os.environ['KEY']}\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n".encode()

running, refused, cut_after = [], 0, []
for _ in range(clients):
    client = socket.socket()
    client.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4096)
    client.connect(("gateway", 8080))
    client.sendall(head + body)
    client.setblocking(False)
    running.append([client, b""])

started = time.time()
for second in range(1, seconds + 1):
    for one in list(running):
        client, first = one
        left = speed
        try:
            while left > 0:
                data = client.recv(left)
                if not data:
                    raise ConnectionError
                left -= len(data)
                one[1] = first = first or data[:15]
        except BlockingIOError:
            pass
        except ConnectionError:
            running.remove(one)
            cut_after.append(round(time.time() - started))
        if first and not first.startswith(b"HTTP/1.1 200"):
            running.remove(one) if one in running else None
            refused += 1
    time.sleep(max(0, started + second - time.time()))

print(json.dumps({"still_reading": len(running), "refused": refused, "cut": len(cut_after), "cut_after_s": [min(cut_after), max(cut_after)] if cut_after else None}))
