#!/usr/bin/env python3
"""ARVoiceIme Phase 0 探测脚本：验证 DeepSeek ASR 接口的采集、时延、质量与成本。

只依赖 Python 标准库 + pw-record（录音）+ ffmpeg（仅 --file 转换时）。

用法示例：
  # 1) 只验证录音与电平（不需要 API Key）
  python3 scripts/phase0_probe.py --dry-run --seconds 3

  # 2) 交互式 push-to-talk，模拟真实输入法：Enter 开始，Enter 结束，重复 5 次
  export DEEPSEEK_API_KEY=sk-...
  python3 scripts/phase0_probe.py --runs 5

  # 3) 固定时长（无终端/脚本化）：录 5 秒，重复 3 次
  python3 scripts/phase0_probe.py --seconds 5 --runs 3

  # 4) 直接转写已有音频文件（任意格式，经 ffmpeg 转 16k 单声道 WAV）
  python3 scripts/phase0_probe.py --file speech.m4a

API Key 读取顺序：--api-key-file > 环境变量 DEEPSEEK_API_KEY > ~/.config/arvoice-ime/api_key
音频与转写结果只保存在本机输出目录（默认 ~/.cache/arvoice-probe/<时间戳>/）。
"""

import argparse
import io
import json
import math
import os
import secrets
import shutil
import signal
import statistics
import struct
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import wave
from datetime import datetime
from pathlib import Path

ASR_URL = "https://api.deepseek.com/v1/tools/asr"
RATE = 16000
CHANNELS = 1
MAX_BYTES = 8 * 1024 * 1024
MAX_SECONDS = 120.0
ALLOWED_WAV_RATES = {8000, 16000, 22050, 24000, 32000, 44100, 48000}
PRICE_LIST_PER_HOUR = 0.78   # 元/小时（刊例价）
PRICE_PROMO_PER_HOUR = 0.39  # 元/小时（限时 5 折）
SILENCE_PEAK = 300           # 峰值低于此值视为可能静音/麦克风未开


# ---------------------------------------------------------------- API Key

def load_api_key(args):
    if args.api_key_file:
        p = Path(args.api_key_file).expanduser()
        key = p.read_text(encoding="utf-8").strip()
        if not key:
            sys.exit(f"错误：{p} 为空")
        return key
    env = os.environ.get("DEEPSEEK_API_KEY", "").strip()
    if env:
        return env
    default = Path.home() / ".config/arvoice-ime/api_key"
    if default.is_file():
        mode = default.stat().st_mode & 0o777
        if mode & 0o077:
            print(f"警告：{default} 权限为 {oct(mode)}，建议 chmod 600", file=sys.stderr)
        key = default.read_text(encoding="utf-8").strip()
        if key:
            return key
    sys.exit(
        "错误：未找到 DeepSeek API Key。请设置环境变量 DEEPSEEK_API_KEY，\n"
        "      或写入 ~/.config/arvoice-ime/api_key（建议 chmod 600），\n"
        "      或用 --api-key-file 指定文件。"
    )


# ---------------------------------------------------------------- 录音

def analyze_pcm(pcm):
    n = len(pcm) // 2
    if n == 0:
        return {"rms": 0.0, "peak": 0, "dbfs": -120.0}
    samples = struct.unpack(f"<{n}h", pcm[: n * 2])
    rms = math.sqrt(sum(x * x for x in samples) / n)
    peak = max(abs(x) for x in samples)
    dbfs = 20 * math.log10(rms / 32768.0) if rms > 0 else -120.0
    return {"rms": rms, "peak": peak, "dbfs": dbfs}


def pcm_to_wav(pcm, rate=RATE, channels=CHANNELS):
    buf = io.BytesIO()
    with wave.open(buf, "wb") as w:
        w.setnchannels(channels)
        w.setsampwidth(2)  # 16-bit PCM
        w.setframerate(rate)
        w.writeframes(pcm)
    return buf.getvalue()


def record_pcm(seconds=None, interactive=False, raw_path=None):
    """调用 pw-record 采集 16k/单声道/s16 原始 PCM。

    interactive=True 时：Enter 开始，Enter 结束；否则固定录 seconds 秒。
    """
    if shutil.which("pw-record") is None:
        raise RuntimeError("未找到 pw-record（PipeWire），请安装 pipewire-bin")
    if raw_path is None:
        fd, raw_path = tempfile.mkstemp(prefix="arvoice-rec-", suffix=".raw")
        os.close(fd)
    err_path = raw_path + ".err"
    cmd = [
        "pw-record", "--rate", str(RATE), "--channels", str(CHANNELS),
        "--format", "s16", raw_path,
    ]
    with open(err_path, "wb") as errf:
        proc = subprocess.Popen(cmd, stdout=subprocess.DEVNULL, stderr=errf)
    t0 = time.monotonic()
    try:
        if interactive:
            input("录音中… 说完后按 Enter 停止 ")
        else:
            time.sleep(seconds)
    except (KeyboardInterrupt, EOFError):
        pass
    finally:
        proc.send_signal(signal.SIGINT)
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()
    elapsed = time.monotonic() - t0
    pcm = Path(raw_path).read_bytes()
    err_text = ""
    if Path(err_path).exists():
        err_text = Path(err_path).read_text(encoding="utf-8", errors="replace").strip()
        os.unlink(err_path)
    os.unlink(raw_path)
    if not pcm:
        raise RuntimeError(f"pw-record 未录到数据：{err_text or '未知错误'}")
    return pcm, elapsed


# ---------------------------------------------------------------- 文件输入

def load_audio_file(path):
    """用 ffmpeg 把任意音频转成 16k/单声道/s16 WAV，返回 (wav_bytes, pcm)。"""
    src = Path(path).expanduser()
    if not src.is_file():
        sys.exit(f"错误：文件不存在：{src}")
    if shutil.which("ffmpeg") is None:
        sys.exit("错误：--file 模式需要 ffmpeg")
    with tempfile.NamedTemporaryFile(prefix="arvoice-conv-", suffix=".wav", delete=False) as tf:
        out = tf.name
    try:
        r = subprocess.run(
            ["ffmpeg", "-y", "-loglevel", "error", "-i", str(src),
             "-ar", str(RATE), "-ac", str(CHANNELS), "-c:a", "pcm_s16le", out],
            capture_output=True, text=True,
        )
        if r.returncode != 0:
            sys.exit(f"错误：ffmpeg 转换失败：{r.stderr.strip()}")
        data = Path(out).read_bytes()
    finally:
        if os.path.exists(out):
            os.unlink(out)
    with wave.open(io.BytesIO(data), "rb") as w:
        frames = w.readframes(w.getnframes())
        rate = w.getframerate()
        ch = w.getnchannels()
        sw = w.getsampwidth()
    if sw != 2 or rate not in ALLOWED_WAV_RATES or ch not in (1, 2):
        sys.exit(f"错误：转换后的 WAV 不符合要求（rate={rate}, ch={ch}, sw={sw}）")
    return data, frames


def split_wav(wav_bytes, max_seconds=MAX_SECONDS):
    """把超长 WAV 切成 ≤ max_seconds 的段，返回 [(wav_bytes, pcm, seconds), ...]。"""
    with wave.open(io.BytesIO(wav_bytes), "rb") as w:
        rate, ch = w.getframerate(), w.getnchannels()
        pcm = w.readframes(w.getnframes())
    frame_size = ch * 2
    max_frames = int(max_seconds * rate)
    chunks = []
    for start in range(0, len(pcm) // frame_size, max_frames):
        part = pcm[start * frame_size:(start + max_frames) * frame_size]
        if len(part) < frame_size * rate * 0.2:  # 丢弃不足 0.2s 的尾巴
            continue
        chunks.append((pcm_to_wav(part, rate, ch), part, len(part) / frame_size / rate))
    return chunks


# ---------------------------------------------------------------- ASR 请求

def call_asr(wav_bytes, api_key, timeout=90, max_attempts=3):
    boundary = "----arvoice" + secrets.token_hex(16)
    body = (
        f"--{boundary}\r\n"
        'Content-Disposition: form-data; name="file"; filename="audio.wav"\r\n'
        "Content-Type: audio/wav\r\n\r\n"
    ).encode() + wav_bytes + f"\r\n--{boundary}--\r\n".encode()
    headers = {
        "Authorization": f"Bearer {api_key}",
        "Content-Type": f"multipart/form-data; boundary={boundary}",
        "User-Agent": "arvoice-phase0/0.1",
    }
    last_err = None
    for attempt in range(1, max_attempts + 1):
        req = urllib.request.Request(ASR_URL, data=body, headers=headers, method="POST")
        t0 = time.monotonic()
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                raw = resp.read()
                latency_ms = (time.monotonic() - t0) * 1000
            data = json.loads(raw.decode("utf-8"))
            return {
                "ok": True, "status": 200, "latency_ms": latency_ms,
                "text": data.get("text", ""), "duration_ms": data.get("duration_ms"),
                "request_id": data.get("request_id"), "attempts": attempt,
            }
        except urllib.error.HTTPError as e:
            detail = e.read().decode("utf-8", errors="replace")[:500]
            latency_ms = (time.monotonic() - t0) * 1000
            last_err = {"ok": False, "status": e.code, "latency_ms": latency_ms,
                        "error": detail, "attempts": attempt}
            if e.code in (429, 503, 504) and attempt < max_attempts:
                wait = 2 ** attempt
                print(f"  接口返回 {e.code}，{wait}s 后重试（第 {attempt}/{max_attempts - 1} 次）…")
                time.sleep(wait)
                continue
            return last_err
        except (urllib.error.URLError, TimeoutError, OSError) as e:
            latency_ms = (time.monotonic() - t0) * 1000
            last_err = {"ok": False, "status": None, "latency_ms": latency_ms,
                        "error": f"{type(e).__name__}: {e}", "attempts": attempt}
            if attempt < max_attempts:
                wait = 2 ** attempt
                print(f"  网络错误（{e}），{wait}s 后重试…")
                time.sleep(wait)
                continue
            return last_err
    return last_err


def describe_http_error(status, err):
    mapping = {
        400: "音频不是 16 位 PCM WAV / Ogg Opus，或缺少 file 字段",
        401: "API Key 无效或未授权",
        402: "账户余额不足",
        408: "上传超时（10 分钟内未完成）",
        413: "文件超过 8 MiB",
        429: "并发超过 50 上限",
        503: "服务繁忙",
        504: "识别超时",
    }
    if status is None:
        return f"网络错误：{err}"
    return f"HTTP {status}：{mapping.get(status, '未知错误')}；{err}"


# ---------------------------------------------------------------- 统计与输出

def cost_cny(seconds, per_hour):
    return seconds / 3600.0 * per_hour


def print_result(idx, total, rec, res, wav_bytes, audio_seconds):
    print(f"\n===== 第 {idx}/{total} 次 =====")
    lvl = rec["level"]
    clip = "（峰值触顶，可能削波）" if lvl["peak"] >= 32767 else ""
    print(f"录音: {audio_seconds:.2f}s | RMS {lvl['dbfs']:.1f} dBFS | 峰值 {lvl['peak']}{clip} | WAV {len(wav_bytes)/1024:.1f} KB")
    if lvl["peak"] < SILENCE_PEAK:
        print("  ⚠ 电平很低，可能麦克风静音或未选中正确输入设备")
    if res is None:
        return
    if not res["ok"]:
        print(f"❌ 请求失败（{res['attempts']} 次尝试）：{describe_http_error(res['status'], res.get('error', ''))}")
        return
    text = res["text"]
    chars = len(text.replace(" ", ""))
    cps = chars / audio_seconds if audio_seconds > 0 else 0
    print(f"✓ 往返耗时 {res['latency_ms']:.0f} ms（上传+推理，重试 {res['attempts']} 次）| duration_ms={res['duration_ms']}")
    print(f"文本（{len(text)} 字符，{cps:.2f} 字/秒）: {text}")
    print(f"费用: 刊例 ¥{cost_cny(audio_seconds, PRICE_LIST_PER_HOUR):.4f} | 折扣 ¥{cost_cny(audio_seconds, PRICE_PROMO_PER_HOUR):.4f}")


def save_outputs(out_dir, records, wav_files):
    out_dir.mkdir(parents=True, exist_ok=True)
    with open(out_dir / "results.jsonl", "w", encoding="utf-8") as f:
        for r in records:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    for name, data in wav_files:
        (out_dir / name).write_bytes(data)


def summarize(runs, out_dir):
    ok = [r for r in runs if r.get("asr", {}).get("ok")]
    print("\n================ Phase 0 汇总 ================")
    print(f"有效次数: {len(ok)}/{len(runs)}")
    if ok:
        lat = [r["asr"]["latency_ms"] for r in ok]
        total_audio = sum(r["audio_seconds"] for r in ok)
        total_chars = sum(len(r["asr"]["text"].replace(" ", "")) for r in ok)
        print(f"请求往返时延: 中位数 {statistics.median(lat):.0f} ms | 最小 {min(lat):.0f} ms | 最大 {max(lat):.0f} ms")
        print(f"总音频时长: {total_audio:.1f}s（{total_audio/60:.2f} 分钟）| 总字数: {total_chars}")
        if total_audio > 0:
            print(f"平均吐字速度: {total_chars/total_audio:.2f} 字/秒（口述参考 3~5 字/秒，明显偏低可能漏字/多空白）")
            print(f"本次估算费用: 刊例 ¥{cost_cny(total_audio, PRICE_LIST_PER_HOUR):.4f} | 折扣 ¥{cost_cny(total_audio, PRICE_PROMO_PER_HOUR):.4f}")
            hourly = total_audio / 3600.0
            print(f"折合: ¥{PRICE_LIST_PER_HOUR:.2f}/小时（刊例）| ¥{PRICE_PROMO_PER_HOUR:.2f}/小时（折扣）")
        print(f"平均请求耗时 / 音频时长: {statistics.mean(lat)/1000 / statistics.mean(r['audio_seconds'] for r in ok) * 100:.1f}%")
    print(f"本次产物目录: {out_dir}")
    print("  - run*.wav：原始录音，可回听核对错字")
    print("  - results.jsonl：每次的时延/文本/费用/电平")


# ---------------------------------------------------------------- 主流程

def parse_args():
    p = argparse.ArgumentParser(description="ARVoiceIme Phase 0: DeepSeek ASR 可行性探测")
    p.add_argument("--runs", type=int, default=3, help="录音次数（默认 3）")
    p.add_argument("--seconds", type=float, default=5.0,
                   help="每次固定录音秒数；交互终端下会忽略并改用 Enter 控制（默认 5）")
    p.add_argument("--file", action="append", default=[],
                   help="转写已有音频文件，可多次指定；指定后忽略 --runs/--seconds")
    p.add_argument("--split", action="store_true", help="--file 超过 120s 时自动按 120s 切分顺序提交")
    p.add_argument("--dry-run", action="store_true", help="只录音并检查电平，不调用 API")
    p.add_argument("--api-key-file", help="从文件读取 API Key（优先于环境变量）")
    p.add_argument("--out", help="输出目录（默认 ~/.cache/arvoice-probe/<时间戳>）")
    p.add_argument("--no-save", action="store_true", help="不保存 wav 与 results.jsonl")
    return p.parse_args()


def main():
    args = parse_args()
    if args.runs < 1:
        sys.exit("错误：--runs 必须 ≥ 1")
    out_dir = Path(args.out).expanduser() if args.out else (
        Path.home() / ".cache/arvoice-probe" / datetime.now().strftime("%Y%m%d-%H%M%S")
    )
    api_key = None
    if not args.dry_run:
        api_key = load_api_key(args)

    runs = []
    wav_files = []

    if args.file:
        if args.dry_run:
            sys.exit("错误：--dry-run 不能与 --file 同时使用")
        for fi, fpath in enumerate(args.file, 1):
            wav_bytes, pcm = load_audio_file(fpath)
            with wave.open(io.BytesIO(wav_bytes), "rb") as w:
                seconds = w.getnframes() / w.getframerate()
            if seconds > MAX_SECONDS and not args.split:
                sys.exit(f"错误：{fpath} 时长 {seconds:.1f}s 超过接口上限 {MAX_SECONDS:.0f}s；加 --split 可自动切分")
            chunks = [(wav_bytes, pcm, seconds)] if seconds <= MAX_SECONDS \
                else split_wav(wav_bytes)
            print(f"\n===== 文件 {fi}/{len(args.file)}: {fpath}（{seconds:.2f}s）=====")
            all_text, total_lat = [], 0.0
            last_res = {}
            for ci, (cwav, cpcm, csec) in enumerate(chunks, 1):
                res = call_asr(cwav, api_key)
                rec = {"ts": datetime.now().isoformat(timespec="seconds"),
                       "source": str(fpath), "chunk": ci, "audio_seconds": csec,
                       "level": analyze_pcm(cpcm), "wav_bytes": len(cwav), "asr": res}
                runs.append(rec)
                if res["ok"]:
                    all_text.append(res["text"])
                    total_lat += res["latency_ms"]
                    last_res = res
                else:
                    print(f"❌ 第 {ci} 段失败：{describe_http_error(res['status'], res.get('error', ''))}")
                if not args.no_save:
                    wav_files.append((f"file{fi}-{ci:02d}.wav", cwav))
            if all_text:
                full = "\n".join(all_text) if len(chunks) > 1 else all_text[0]
                print(f"✓ 文本（{len(all_text)} 段，累计请求 {total_lat:.0f} ms）: {full}")
    else:
        interactive = sys.stdin.isatty() and not args.dry_run
        if args.dry_run:
            interactive = False
        total_runs = args.runs
        if interactive:
            print(f"交互模式：共 {total_runs} 次，每次 Enter 开始 / Enter 结束。Ctrl+C 提前结束。")
        try:
            for idx in range(1, total_runs + 1):
                if interactive:
                    try:
                        input(f"\n[第 {idx}/{total_runs} 次] 按 Enter 开始录音…")
                    except EOFError:
                        interactive = False
                pcm, elapsed = record_pcm(
                    seconds=None if interactive else args.seconds,
                    interactive=interactive,
                )
                wav_bytes = pcm_to_wav(pcm)
                seconds = len(pcm) / 2 / RATE
                level = analyze_pcm(pcm)
                if len(wav_bytes) > MAX_BYTES:
                    print(f"⚠ 本次录音 {len(wav_bytes)/1024/1024:.1f} MiB 超过 8 MiB 上限，已截断到 {MAX_SECONDS:.0f}s")
                    pcm = pcm[: int(MAX_SECONDS * RATE) * 2]
                    wav_bytes = pcm_to_wav(pcm)
                    seconds = len(pcm) / 2 / RATE
                res = None if args.dry_run else call_asr(wav_bytes, api_key)
                print_result(idx, total_runs, {"level": level}, res, wav_bytes, seconds)
                rec = {"ts": datetime.now().isoformat(timespec="seconds"),
                       "source": "mic", "audio_seconds": seconds,
                       "level": level, "wav_bytes": len(wav_bytes), "asr": res}
                runs.append(rec)
                if not args.no_save:
                    wav_files.append((f"run{idx:02d}.wav", wav_bytes))
        except KeyboardInterrupt:
            print("\n已中断")
    if not args.no_save and (runs or wav_files):
        try:
            save_outputs(out_dir, runs, wav_files)
        except OSError as e:
            print(f"警告：保存产物失败：{e}", file=sys.stderr)
    if args.dry_run:
        if runs:
            ok = sum(1 for r in runs if r["level"]["peak"] >= SILENCE_PEAK)
            print(f"\ndry-run 完成：{ok}/{len(runs)} 次电平正常；未调用 API。")
        sys.exit(0)
    summarize(runs, out_dir if not args.no_save else Path("(未保存)"))


if __name__ == "__main__":
    main()
