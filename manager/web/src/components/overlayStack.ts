// Open drawers and dialogs. Only the innermost one answers Escape (and, for a dialog, traps
// Tab), so one key press never closes a drawer behind the dialog it opened. A dialog always
// outranks a drawer, whatever order their effects ran in; within a layer the latest is on top.
type Layer = 'drawer' | 'dialog';
export type DrawerKind = 'detail' | 'topology' | 'operations';
const stack: { token: symbol; layer: Layer; drawerKind?: DrawerKind }[] = [];
const listeners = new Set<() => void>();

function notify(): void {
  for (const listener of listeners) listener();
}

export function pushOverlay(layer: Layer, drawerKind?: DrawerKind): symbol {
  const token = Symbol(layer);
  stack.push({ token, layer, drawerKind: layer === 'drawer' ? (drawerKind ?? 'detail') : undefined });
  notify();
  return token;
}

export function popOverlay(token: symbol): void {
  const index = stack.findIndex((entry) => entry.token === token);
  if (index >= 0) {
    stack.splice(index, 1);
    notify();
  }
}

export function isTopOverlay(token: symbol): boolean {
  const dialogs = stack.filter((entry) => entry.layer === 'dialog');
  const layer = dialogs.length ? dialogs : stack;
  return layer[layer.length - 1]?.token === token;
}

export function hasDialogOverlay(): boolean {
  return stack.some((entry) => entry.layer === 'dialog');
}

export function hasOpenDrawer(): boolean {
  return stack.some((entry) => entry.layer === 'drawer');
}

export function hasOpenTopologyDrawer(): boolean {
  return stack.some((entry) => entry.layer === 'drawer' && entry.drawerKind === 'topology');
}

export function hasOpenOperationsDrawer(): boolean {
  return stack.some((entry) => entry.layer === 'drawer' && entry.drawerKind === 'operations');
}

export function hasAnyOverlay(): boolean {
  return stack.length > 0;
}

export function subscribeOverlayStack(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}
