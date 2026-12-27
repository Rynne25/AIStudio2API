let overlayPressed: EventTarget | null = null

export function pressOverlay(event: PointerEvent): void {
  overlayPressed = event.target === event.currentTarget ? event.currentTarget : null
}

// dismissOverlay 在按下与松开都直接落在遮罩上时执行 close，对话框内开始的拖选在遮罩上松开不关闭
export function dismissOverlay(event: MouseEvent, close: () => void): void {
  if (overlayPressed === event.currentTarget && event.target === event.currentTarget) close()
  overlayPressed = null
}
