# Stand-in for the helper: owns a pty running a program, keeps recent output,
# and serves it to any client that connects on a Unix socket.
import os, pty, select, socket, sys
sock_path, cmd = sys.argv[1], sys.argv[2:]
pid, fd = pty.fork()
if pid == 0:
    os.execvp(cmd[0], cmd)
if os.path.exists(sock_path): os.unlink(sock_path)
srv = socket.socket(socket.AF_UNIX); srv.bind(sock_path); srv.listen()
buf, clients = b"", []
while True:
    r, _, _ = select.select([fd, srv] + clients, [], [])
    for x in r:
        if x is srv:
            c, _ = srv.accept(); c.sendall(buf); clients.append(c)   # replay on attach
        elif x == fd:
            try: data = os.read(fd, 65536)
            except OSError: sys.exit(0)
            buf = (buf + data)[-65536:]
            for c in clients[:]:
                try: c.sendall(data)
                except OSError: clients.remove(c)
        else:
            data = x.recv(65536)
            if data: os.write(fd, data)
            else: clients.remove(x); x.close()
