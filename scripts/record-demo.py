#!/usr/bin/env python3
"""真实终端录屏：pty 里跑真命令 → pyte（真实 VT100 模拟器）解析 → 逐帧渲染 → ffmpeg 合成。

不是"画一个终端"，画面里每一行都是进程 stdout 经 VT 解析后的网格。

前置：
  - loom 二进制与 loom-plugin-http-raw（默认在 dist/，可用 LOOM_BIN_DIR 覆盖）
  - 一个已配置实例的 LOOM_HOME（默认 ~/.config/loom；本脚本按默认 home 走）
  - python3 + pip install pyte pillow；ffmpeg；DejaVu Sans Mono + Noto Sans CJK 字体

用法：
  LOOM_BIN_DIR=dist REC_OUT=dist/demo-record python3 scripts/record-demo.py
  ffmpeg -framerate 10 -i dist/demo-record/frames/f%05d.png -vf scale=1028:-2 \
         -c:v libx264 -pix_fmt yuv420p -crf 24 -movflags +faststart -an assets/demo/loom-demo.mp4

场景（每次录制固定同一组，保证可复现）：一份 OpenAPI spec 长出的命令树 → 该命令的派生 flag
→ 真打 petstore3 → --dry-run 只算不发 → stdin 当请求体打 httpbin → 缺必填参数 fail-closed。
"""
import os, pty, select, time, shutil, json, unicodedata, hashlib
import pyte
from PIL import Image, ImageDraw, ImageFont

W, H = 118, 30
FPS = 10
ROOT = os.environ.get("REC_OUT", "dist/demo-record")
OUT = os.path.join(ROOT, "frames")
SHOTS = os.path.join(ROOT, "shots")
FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf"
FONTB = "/usr/share/fonts/truetype/dejavu/DejaVuSansMono-Bold.ttf"
CJK = "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"
CJKB = "/usr/share/fonts/opentype/noto/NotoSansCJK-Bold.ttc"

BG = (13, 16, 23)
FG = (214, 222, 235)
CURSOR = (120, 200, 255)

BASE = {
    "black": (40, 44, 52), "red": (224, 108, 117), "green": (152, 195, 121),
    "brown": (209, 154, 102), "yellow": (229, 192, 123), "blue": (97, 175, 239),
    "magenta": (198, 120, 221), "cyan": (86, 182, 194), "white": (220, 223, 228),
}
BRIGHT = {
    "black": (90, 96, 110), "red": (240, 130, 140), "green": (170, 210, 140),
    "brown": (230, 180, 120), "yellow": (240, 210, 140), "blue": (120, 190, 250),
    "magenta": (215, 145, 235), "cyan": (110, 205, 215), "white": (245, 247, 250),
}


def xterm256(i):
    i = int(i)
    if i < 16:
        name = ["black", "red", "green", "brown", "blue", "magenta", "cyan", "white"][i % 8]
        return (BRIGHT if i >= 8 else BASE)[name]
    if i < 232:
        i -= 16
        r, g, b = i // 36, (i % 36) // 6, i % 6
        conv = lambda v: 0 if v == 0 else 55 + v * 40
        return (conv(r), conv(g), conv(b))
    v = 8 + (i - 232) * 10
    return (v, v, v)


def color(c, default, bright=False):
    if c is None or c == "default":
        return default
    if isinstance(c, int) or (isinstance(c, str) and c.isdigit()):
        return xterm256(int(c))
    if isinstance(c, str) and c in BASE:
        return (BRIGHT if bright else BASE)[c]
    return default


def wide(c):
    return unicodedata.east_asian_width(c) in ("W", "F")


def screen_sig(screen):
    h = hashlib.sha1()
    h.update(f"{screen.cursor.y},{screen.cursor.x}".encode())
    for y in range(H):
        row = screen.buffer[y]
        h.update("".join((row[x].data or "") for x in range(W)).encode("utf-8", "replace"))
        h.update("".join(f"{row[x].fg}{row[x].bg}{int(bool(row[x].bold))}{int(bool(row[x].reverse))}"
                         for x in range(W)).encode())
    return h.hexdigest()


def render(screen, fa, fab, fc, fcb, scale=1, cursor=False, pad=18):
    cw = fa.getlength("M")
    lh = int(fa.size * 1.34)
    img = Image.new("RGB", (int(W * cw + pad * 2), int(H * lh + pad * 2)), BG)
    d = ImageDraw.Draw(img)
    for y in range(H):
        row = screen.buffer[y]
        x = 0
        while x < W:
            c = row[x]
            data = c.data or ""
            if not data:
                x += 1
                continue
            fgv = color(c.fg, FG, c.bold)
            bgv = color(c.bg, BG)
            if c.reverse:
                fgv, bgv = bgv, fgv
            if wide(data):
                run, x2 = data, x + 1
            else:
                run, x2 = "", x
                while x2 < W:
                    n = row[x2]
                    if not (n.data or ""):
                        break
                    if wide(n.data) or n.fg != c.fg or n.bg != c.bg or n.bold != c.bold or n.reverse != c.reverse:
                        break
                    run += n.data
                    x2 += 1
            x0, y0 = pad + x * cw, pad + y * lh
            if bgv != BG:
                d.rectangle([x0, y0 + 2, x0 + (x2 - x) * cw, y0 + lh - 2], fill=bgv)
            if wide(data):
                d.text((x0, y0 + 1), run, font=(fcb if c.bold else fc), fill=fgv)
            else:
                d.text((x0, y0), run, font=(fab if c.bold else fa), fill=fgv)
            x = x2
    if cursor:
        cy, cx = screen.cursor.y, screen.cursor.x
        if 0 <= cy < H and 0 <= cx < W:
            d.rectangle([int(pad + cx * cw), int(pad + cy * lh + 2),
                         int(pad + (cx + 1) * cw), int(pad + cy * lh + lh - 2)], outline=CURSOR)
    if scale != 1:
        img = img.resize((img.width * scale, img.height * scale), Image.LANCZOS)
    return img


BIN_DIR = os.environ.get("LOOM_BIN_DIR", os.path.join(os.getcwd(), "dist"))
PS1 = os.environ.get("REC_PS1", "\\[\\e[38;5;114m\\]loom\\[\\e[0m\\] \\[\\e[38;5;245m\\]~\\[\\e[0m\\] $ ")
PRELUDE = os.environ.get("REC_CLEAR", "clear")


def main():
    shutil.rmtree(OUT, ignore_errors=True)
    shutil.rmtree(SHOTS, ignore_errors=True)
    os.makedirs(OUT, exist_ok=True)
    os.makedirs(SHOTS, exist_ok=True)

    screen = pyte.Screen(W, H)
    stream = pyte.Stream(screen)

    def fonts(sz):
        return (ImageFont.truetype(FONT, sz), ImageFont.truetype(FONTB, sz),
                ImageFont.truetype(CJK, sz), ImageFont.truetype(CJKB, sz))

    fa, fab, fc, fcb = fonts(14)
    fa2, fab2, fc2, fcb2 = fonts(23)

    pid, fd = pty.fork()
    if pid == 0:
        env = dict(os.environ)
        env.update(TERM="xterm-256color", HOME=os.environ.get("HOME", "/tmp"),
                   PATH=BIN_DIR + os.pathsep + env.get("PATH", ""),
                   PS1=PS1, LANG="C.UTF-8", LC_ALL="C.UTF-8")
        # --norc/--noprofile：不吃用户 rc，PS1 由环境带入，保证每次录制画面一致
        os.execvpe("bash", ["bash", "--norc", "--noprofile", "-i"], env)

    import fcntl, termios, struct
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", H, W, 0, 0))

    state = {"frames": 0, "last": time.time(), "sig": None, "lastpng": None}

    def tick():
        now = time.time()
        if now - state["last"] < 1.0 / FPS:
            return
        state["last"] = now
        s = screen_sig(screen)
        n = state["frames"]
        path = f"{OUT}/f{n:05d}.png"
        if s == state["sig"] and state["lastpng"]:
            shutil.copyfile(state["lastpng"], path)   # 画面没变：直接复用上一帧
        else:
            render(screen, fa, fab, fc, fcb, cursor=True).save(path)
            state["sig"], state["lastpng"] = s, path
        state["frames"] = n + 1

    def pump(dur):
        end = time.time() + dur
        while time.time() < end:
            r, _, _ = select.select([fd], [], [], 0.01)
            if r:
                try:
                    data = os.read(fd, 65536)
                except OSError:
                    data = b""
                if data:
                    stream.feed(data.decode("utf-8", "replace"))
            tick()

    def shot(name):
        render(screen, fa2, fab2, fc2, fcb2, scale=2).save(f"{SHOTS}/{name}.png")

    def run(cmd, dur, head_shot=None, head_wait=0.5):
        for ch in cmd:
            os.write(fd, ch.encode())
            pump(0.012)
        os.write(fd, b"\r")
        if head_shot:
            pump(head_wait)
            shot(head_shot)
            pump(max(0.0, dur - head_wait))
        else:
            pump(dur)

    os.write(fd, (PRELUDE + "\r").encode())
    pump(0.5)
    run("loom http --help 2>&1 | head -16", 1.6, head_shot="01-help-tree", head_wait=1.4)
    run("loom http find-pets-by-status --help 2>&1", 1.5, head_shot="02-derived-flags", head_wait=1.3)
    run("loom http find-pets-by-status --status available --instance pets \\\n  | jq -c '[.result.body|fromjson|.[]|.name]|.[0:3]'", 2.3, head_shot="03-real-call", head_wait=2.1)
    run("loom http get-pet-by-id --dry-run --pet-id 7 --instance pets | jq -c .result.request", 1.8, head_shot="04-dry-run", head_wait=1.6)
    run("echo '{\"name\":\"loom-dog\"}' | loom http send --instance bin --method POST \\\n  --path /anything --body - | jq -c '.result.body|fromjson|{url,json}'", 2.4, head_shot="05-stdin-body", head_wait=2.2)
    run("loom http get-pet-by-id --instance pets 2>&1 | jq -c '.error|{code,message}'", 1.8, head_shot="06-fail-closed", head_wait=1.6)
    pump(0.4)
    try:
        os.write(fd, b"exit\r")
    except OSError:
        pass
    pump(0.2)
    print(json.dumps({"frames": state["frames"], "fps": FPS}))


if __name__ == "__main__":
    main()
