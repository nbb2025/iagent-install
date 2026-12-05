import { createHash } from 'node:crypto'

const body = `---
name: imagegen
description: 使用配置的生图模型生成或编辑插图、照片、横幅和项目图片，支持参考图、变体和批量生成。
---

# 生图

在代理模式调用 \`generate_images\`。用户可在「工作台设置 → 设备能力」选择生图分组和模型。通常省略 \`model\`，使用设备配置。指定 \`model\` 时，使用所选生图分组支持的模型 ID。

## 准备请求

- 保留用户要求的主体、构图、风格、准确文字和约束。项目图片应说明用途和构图，已有的 SVG/CSS 图标适合用项目工具编辑。
- 编辑时在 \`images\` 传原图路径，每项最多四张。路径须位于当前项目、会话附件目录或当前会话的生成目录。后续编辑可使用上一次成功结果的路径。
- 在 \`items\` 中提供 \`prompt\`。同一提示词的多个变体可设置 \`count\`，不同内容分别提交。一次最多十张。

## 交付

工具按顺序返回每张图的状态和本机路径。会话会自动展示成功的图片，直接说明完成数量和失败或取消的项目即可。每张图可能单独计费。查询中断或受理结果不明时，服务可能仍在处理，请等用户明确要求再重试。若用户要求把图片用于项目，将选中的文件复制到指定位置并更新引用。
`

export const builtinSkills = [{
  id: 'builtin:imagegen', kind: 'skill', project: '', name: 'imagegen',
  description: '使用配置的生图模型生成或编辑插图、照片、横幅和项目图片，支持参考图、变体和批量生成。',
  body, paths: ['SKILL.md'], builtin: true,
  contentVersion: createHash('sha256').update(body).digest('hex'),
}]
