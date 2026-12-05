"""
dsh_pack.py — Blender 工程资源打包 / 预检

为什么需要它：
    Blender 工程里的贴图、HDRI、缓存通常是外部文件引用。把 .blend 拷到另一台
    机器上，路径对不上就会满屏粉色。这个脚本把所有外部资源**打包进 .blend
    本身**，同步到强机时只需要传一个文件，从根上避免路径问题。

用法（命令行，不打开界面）：
    预检（只报告，不修改）：
        blender -b scene.blend --python dsh_pack.py -- --check

    打包并另存为新文件：
        blender -b scene.blend --python dsh_pack.py -- --out scene_packed.blend

    打包 + 按帧渲染：
        blender -b scene_packed.blend -o //output/f_#### -F PNG -a

退出码：
    0  一切正常
    2  存在缺失资源（此时不要提交渲染）
"""

import os
import sys

import bpy


def parse_args():
    argv = sys.argv
    if "--" in argv:
        argv = argv[argv.index("--") + 1 :]
    else:
        argv = []
    check_only = "--check" in argv
    out_path = None
    if "--out" in argv:
        idx = argv.index("--out")
        if idx + 1 < len(argv):
            out_path = argv[idx + 1]
    return check_only, out_path


def collect_missing():
    """列出所有引用外部文件但实际不存在的资源。"""
    missing = []
    for img in bpy.data.images:
        if img.source != "FILE":
            continue
        if img.packed_file is not None:
            continue
        raw = bpy.path.abspath(img.filepath)
        if not raw:
            continue
        if not os.path.exists(raw):
            missing.append({"type": "image", "name": img.name, "path": raw})

    for lib in bpy.data.libraries:
        raw = bpy.path.abspath(lib.filepath)
        if raw and not os.path.exists(raw):
            missing.append({"type": "library", "name": lib.name, "path": raw})

    for cache in bpy.data.cache_files:
        raw = bpy.path.abspath(cache.filepath)
        if raw and not os.path.exists(raw):
            missing.append({"type": "cache", "name": cache.name, "path": raw})

    for sound in bpy.data.sounds:
        if sound.packed_file is not None:
            continue
        raw = bpy.path.abspath(sound.filepath)
        if raw and not os.path.exists(raw):
            missing.append({"type": "sound", "name": sound.name, "path": raw})

    return missing


def main():
    check_only, out_path = parse_args()

    scene = bpy.context.scene
    frame_range = (scene.frame_start, scene.frame_end)
    engine = scene.render.engine

    missing = collect_missing()
    images_total = len([i for i in bpy.data.images if i.source == "FILE"])
    images_packed = len([i for i in bpy.data.images if i.packed_file is not None])

    print("=" * 60)
    print("DSH-PREFLIGHT")
    print(f"file         : {bpy.data.filepath}")
    print(f"engine       : {engine}")
    print(f"frames       : {frame_range[0]} - {frame_range[1]}")
    print(f"images       : {images_packed}/{images_total} packed")
    print(f"missing      : {len(missing)}")
    for m in missing:
        print(f"  - [{m['type']}] {m['name']} -> {m['path']}")
    print("=" * 60)

    if check_only:
        sys.exit(2 if missing else 0)

    if missing:
        # 缺资源时仍然打包能打包的，但明确告诉调用方不要继续渲染
        print("WARNING: 存在缺失资源，打包后渲染仍会失败。")
        bpy.ops.file.pack_all()
        sys.exit(2)

    bpy.ops.file.pack_all()

    target = out_path or (os.path.splitext(bpy.data.filepath)[0] + "_packed.blend")
    bpy.ops.wm.save_as_mainfile(filepath=os.path.abspath(target), copy=True)
    print(f"PACKED -> {os.path.abspath(target)}")
    sys.exit(0)


if __name__ == "__main__":
    main()
