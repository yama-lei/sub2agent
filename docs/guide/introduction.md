# sub2agent是什么？
sub2agent名字戏仿自“sub2api”，sub2api将订阅（subscribion）转成可以调用的api，而我们将订阅转成可以直接用的agent。

任意客户端只需要下载一个CLI即可连接Agent服务，Agent跑在云端的沙盒，云端Agent通过mcp来操作本地的环境；云端Agent的TUI界面转发到本地显示，本地体验到的是原滋原味的TUI。

## 为什么要这么做？

答曰：为了避免反代带来的封号危险，同时又实现Agent共享；此外，保证账号环境的稳定。

ClaudeCode和Antigravity都明确不支持反代，Codex对于反代分发存在降智的可能，`sub2agent`不做任何反代，只是简单的转发Agent的行为。 

Agent只跑在云端环境，有稳定的网络出口，避免本地网络环境波动（比如忘记切换梯子）导致封号。


