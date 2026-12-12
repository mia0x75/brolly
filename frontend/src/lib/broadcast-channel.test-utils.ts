export class TestBroadcastChannel {
  static peers = new Set<TestBroadcastChannel>();
  onmessage: ((event: MessageEvent<unknown>) => void) | null = null;

  constructor(readonly name: string) {
    TestBroadcastChannel.peers.add(this);
  }

  postMessage(data: unknown) {
    for (const peer of TestBroadcastChannel.peers) {
      if (peer !== this && peer.name === this.name)
        peer.onmessage?.(new MessageEvent("message", { data }));
    }
  }

  close() {
    TestBroadcastChannel.peers.delete(this);
  }
}
