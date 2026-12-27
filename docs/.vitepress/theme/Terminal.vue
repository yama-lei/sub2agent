<script setup lang="ts">
import { computed } from 'vue'
import { useData } from 'vitepress'

const { lang } = useData()
const text = computed(() => lang.value.startsWith('en')
  ? {
      label: 'Terminal example: starting sub in a local project',
      title: 'Terminal',
      server: ['Server', 'Codex runs in a Linux sandbox'],
      local: ['Local', 'Tools run in this project'],
    }
  : {
      label: '使用 sub 启动本地项目的终端示例',
      title: '终端',
      server: ['服务端', '在 Linux 沙箱中运行 Codex'],
      local: ['本地', '在当前项目中执行工具'],
    })
</script>

<template>
  <figure class="terminal-example" :aria-label="text.label">
    <figcaption class="terminal-caption">
      <span class="terminal-icon" aria-hidden="true">&gt;_</span>
      {{ text.title }}
    </figcaption>
    <div class="terminal-body">
      <div class="terminal-prompt"><span>~/projects/demo</span><span aria-hidden="true"> $</span></div>
      <code class="terminal-command">sub --agent codex</code>
      <dl class="terminal-details">
        <div><dt>{{ text.server[0] }}</dt><dd>{{ text.server[1] }}</dd></div>
        <div><dt>{{ text.local[0] }}</dt><dd>{{ text.local[1] }}</dd></div>
      </dl>
    </div>
  </figure>
</template>
