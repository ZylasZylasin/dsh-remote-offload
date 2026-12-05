# 第三方组件声明

本项目的 Windows 程序（`dsh-remote.exe` 与安装器）以静态链接方式包含下列开源组件。
按各自许可证要求，在此复现版权声明、许可条件与免责声明。

| 组件 | 版本 | 用途 | 许可证 | 版权 |
|---|---|---|---|---|
| github.com/lxn/walk | v0.0.0-20210112085537-c389da54e794 | Win32 窗口、托盘、通用控件封装 | BSD-3-Clause | Copyright (c) 2010 The Walk Authors. All rights reserved. |
| github.com/lxn/win | v0.0.0-20210218163916-a377121e959e | Win32 API 绑定（walk 的依赖） | BSD-3-Clause | Copyright (c) 2010 The win Authors. All rights reserved. |
| golang.org/x/sys | v0.20.0 | 系统调用封装 | BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |
| Go 标准库（Go 1.21） | 1.21 | 运行时与标准库 | BSD-3-Clause | Copyright (c) 2009 The Go Authors. All rights reserved. |

以下组件**仅在构建期**使用，不随任何产物分发：

| 组件 | 用途 | 许可证 |
|---|---|---|
| github.com/akavel/rsrc | 将 `app.manifest` 编译为 Windows 资源（`.syso`） | 见 https://github.com/akavel/rsrc |

弱机侧插件以 `peerDependencies` 方式依赖 dsh 宿主提供的
`@deepseek-ai/cordis` 与 `@deepseek-ai/dsh-tools`，这两个包**不包含在本项目任何分发包内**，
其许可证以 dsh 发行版自带声明为准。

---

## 附录 A：lxn/walk 与 lxn/win 的许可证原文（BSD-3-Clause 变体）

Copyright (c) 2010 The Walk Authors. All rights reserved.
Copyright (c) 2010 The win Authors. All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions
are met:

1. Redistributions of source code must retain the above copyright
   notice, this list of conditions and the following disclaimer.
2. Redistributions in binary form must reproduce the above copyright
   notice, this list of conditions and the following disclaimer in the
   documentation and/or other materials provided with the distribution.
3. The names of the authors may not be used to endorse or promote products
   derived from this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE AUTHORS ``AS IS'' AND ANY EXPRESS OR
IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE IMPLIED WARRANTIES
OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE ARE DISCLAIMED.
IN NO EVENT SHALL THE AUTHORS BE LIABLE FOR ANY DIRECT, INDIRECT,
INCIDENTAL, SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT
NOT LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE OF
THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

## 附录 B：Go 标准库与 golang.org/x/sys 的许可证原文（BSD-3-Clause）

Copyright (c) 2009 The Go Authors. All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above
copyright notice, this list of conditions and the following disclaimer
in the documentation and/or other materials provided with the
distribution.
   * Neither the name of Google Inc. nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
