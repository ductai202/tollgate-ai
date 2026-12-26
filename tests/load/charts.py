"""Draws docs/benchmarks/images/*.svg from docs/benchmarks/data. Usage: python tests/load/charts.py"""

import json, math, pathlib

HOME = pathlib.Path(__file__).resolve().parents[2] / "docs/benchmarks"
INK, SOFT, GRID = "#191919", "#666666", "#e7e7e7"
LEFT, TOP, WIDE, HIGH = 70, 76, 640, 300


def runs(name):
    return json.loads((HOME / f"data/{name}.json").read_text(encoding="utf-8"))["runs"]


def chart(file, title, subtitle, unit, series, y_ticks, log=False):
    """series: (name, colour, [lines of (requests/s, value)]). Each line is one run."""
    x_most = 1000 * math.ceil(max(x for *_, lines in series for line in lines for x, _ in line) / 1000)
    scale = math.log10 if log else float
    low, high = scale(y_ticks[0]), scale(y_ticks[-1])
    px = lambda x: round(LEFT + WIDE * x / x_most, 1)  # noqa: E731
    py = lambda y: round(TOP + HIGH * (1 - (scale(max(y, y_ticks[0])) - low) / (high - low)), 1)  # noqa: E731
    text = lambda x, y, words, colour=SOFT, size=12, more="": f'<text x="{x}" y="{y}" fill="{colour}" font-size="{size}" {more}>{words}</text>'  # noqa: E731
    out = [f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 780 440" font-family="Segoe UI, Helvetica, Arial, sans-serif" role="img" aria-label="{title}">',
           '<rect width="780" height="440" fill="#ffffff"/>', text(LEFT, 26, title, INK, 17, 'font-weight="600"'), text(LEFT, 46, subtitle)]
    for y in y_ticks:
        out += [f'<path d="M{LEFT} {py(y)}H{LEFT + WIDE}" stroke="{GRID}"/>', text(LEFT - 8, py(y) + 4, f"{y:g}", more='text-anchor="end"')]
    for x in range(0, x_most + 1, 1000):
        out.append(text(px(x), TOP + HIGH + 20, f"{x:,}", more='text-anchor="middle"'))
    out += [text(LEFT + WIDE / 2, TOP + HIGH + 42, "Requests per second", more='text-anchor="middle"'), text(LEFT - 50, TOP - 10, unit)]
    for i, (name, colour, lines) in enumerate(series):
        for line in lines:
            out.append(f'<polyline fill="none" stroke="{colour}" stroke-width="2" stroke-opacity="0.8" stroke-linejoin="round" points="{" ".join(f"{px(x)},{py(y)}" for x, y in line)}"/>')
            out += [f'<circle cx="{px(x)}" cy="{py(y)}" r="4" fill="{colour}" stroke="#ffffff" stroke-width="1.5"/>' for x, y in line]
        out += [f'<circle cx="{LEFT + 5 + 230 * i}" cy="{TOP + HIGH + 56}" r="5" fill="{colour}"/>', text(LEFT + 16 + 230 * i, TOP + HIGH + 60, name, INK)]
    (HOME / "images").mkdir(exist_ok=True)
    (HOME / f"images/{file}.svg").write_text("\n".join(out) + "\n</svg>\n", encoding="utf-8", newline="\n")


def p99(run):
    return [(step["rate"], step["ok_ms"]["p(99)"]) for step in run["steps"]]


def cpu(run, name):
    return [(step["rate"], step["containers"][name]["cpu_mean"]) for step in run["steps"]]


BLUE, ORANGE, AQUA, GREY = "#257de0", "#f47230", "#00b894", "#8a8a8a"
limit, proxies, several = runs("limit"), runs("proxies"), runs("several-gateways")
chart("limit", "Slowest 1% of answers, with more and more load", "One gateway with 2 CPUs. Each line is one run and ends where the target could not follow",
      "p99, ms", [("Provider alone", GREY, [p99(r) for r in limit if r["target"] == "provider"]), ("Through the gateway", BLUE, [p99(r) for r in limit if r["target"] == "gateway"])],
      [1, 10, 100, 1000], log=True)
chart("proxies", "CPU time of two equally small proxies", "Three runs each. 100% is one CPU, and each proxy has two",
      "CPU, %", [("Go, net/http", BLUE, [cpu(r, "proxy-go") for r in proxies if r["proxy"] == "go"]), ("ASP.NET Core", ORANGE, [cpu(r, "proxy-dotnet") for r in proxies if r["proxy"] == "aspnetcore"])],
      [0, 25, 50, 75, 100, 125, 150])
chart("several-gateways", "Slowest 1% of answers with 1, 2, and 3 gateways", "Each gateway has 1 CPU. With 3, k6 uses one whole CPU, and is a limit too",
      "p99, ms", [(f"{n} gateway{'s' * (n > 1)}", colour, [p99(r) for r in several if r["gateways"] == n and "steps" in r]) for n, colour in ((1, BLUE), (2, ORANGE), (3, AQUA))],
      [1, 10, 100, 1000], log=True)
