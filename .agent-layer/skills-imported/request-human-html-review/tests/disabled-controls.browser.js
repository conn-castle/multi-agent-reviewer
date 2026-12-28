// Open tests/disabled-controls.html with playwright-cli, then run this file.
// Native mouse gestures matter: dispatching a synthetic click hides this bug.
async page => {
  const cases = [
    ['button', page.locator('#disabled-button'), 'disabled-button'],
    ['nested child', page.locator('#disabled-child'), 'disabled-child'],
    ['disabled fieldset', page.locator('#disabled-input'), 'disabled-input'],
    ['shadow', page.locator('#shadow-disabled'), 'shadow-disabled'],
    ['frame', page.frameLocator('#disabled-frame').locator('#frame-disabled'), 'frame-disabled'],
  ];
  const results=[];
  for(const [name,target,id] of cases){
    await page.evaluate(()=>reviewApi.clearComments());
    await page.locator('.sr-layer .sr-add').click();
    await target.scrollIntoViewIfNeeded();
    const box=await target.boundingBox();
    await page.mouse.click(box.x+box.width/2,box.y+box.height/2);
    const editor=page.locator('.sr-layer textarea[aria-label="Comment"]');
    await editor.waitFor({timeout:2000});
    await editor.fill(`Disabled annotation: ${name}`);
    await page.locator('.sr-layer .sr-save').click();
    const comments=await page.evaluate(()=>reviewApi.getComments());
    if(comments.length!==1||comments[0].element.id!==id)throw Error(name+': wrong annotation target '+JSON.stringify(comments));
    if(name==='shadow'&&!comments[0].element.shadow_path?.length)throw Error('Missing open-shadow target path');
    if(name==='frame'&&comments[0].iframe_path?.[0]?.css_selector!=='#disabled-frame')throw Error('Missing frame target path');
    const disabled=await target.evaluate(el=>Boolean(el.closest(':disabled')));
    if(!disabled)throw Error(name+': annotation enabled the control');
    const actions=await page.evaluate(()=>pageActions);
    if(actions!==0)throw Error(name+': annotation activated the page');
    // Suppression belongs to the annotation gesture; later clicks still work.
    await page.locator('#ordinary-action').click();
    results.push({name,id:comments[0].element.id,disabled,iframe_path:comments[0].iframe_path,shadow_path:comments[0].element.shadow_path});
  }
  if(await page.evaluate(()=>ordinaryActions)!==cases.length)throw Error('Annotation suppressed a later ordinary click');
  return results;
}
