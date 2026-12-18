"""A small sidecar for the VM tests. It leaves a file in /tmp, so the test can see which /tmp the server shares. It
listens on the socket that SOCK names, and answers each connection with the name of its user."""

import os
import pwd
import socket

user = pwd.getpwuid(os.getuid()).pw_name
with open("/tmp/from-sidecar", "w") as f:
    f.write(user)
server = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
server.bind(os.environ["SOCK"])
server.listen()
while True:
    conn, _ = server.accept()
    try:
        conn.sendall((user + "\n").encode())
    except OSError:
        pass  # The gateway's readiness check closes at once.
    conn.close()
