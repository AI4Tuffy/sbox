import assert from 'node:assert/strict'
import { randomBytes, createHash } from 'node:crypto'
import { readFile, mkdir } from 'node:fs/promises'
import path from 'node:path'
import { chromium, expect } from '@playwright/test'

const base=new URL(process.env.SBOX_URL||'http://127.0.0.1:8173')
assert.equal(base.hostname,'127.0.0.1')
const data=process.env.SBOX_DATA||'/var/lib/sbox'
const token=(await readFile(path.join(data,'admin-token'),'utf8')).trim()
const permitted=process.env.SBOX_QUALIFY_PROVIDER_MODEL
assert.ok(permitted)
const browser=await chromium.launch({executablePath:process.env.SBOX_CHROMIUM||undefined})
const evidence=process.env.SBOX_EVIDENCE_DIR
const page=await browser.newPage({viewport:{width:1536,height:1000}})
const errors=[]
page.on('pageerror',e=>errors.push(e.message))
const run=randomBytes(5).toString('hex'), id='ui-'+run, name='Browser '+run, filename='source-'+run+'.txt'
const payload=Buffer.from('SBOX browser '+run+'\n')
async function shot(name){if(evidence){await mkdir(evidence,{recursive:true});await page.screenshot({path:path.join(evidence,name+'.png')})}}
async function get(route){const r=await page.request.get(base.origin+'/api/v1/'+route);assert.equal(r.status(),200);return r.json()}
try {
 await page.goto(base.origin)
 await page.getByLabel('Access token').fill(token)
 await page.getByRole('button',{name:'Connect',exact:true}).click()
 await page.getByRole('button',{name:'Master Session'}).waitFor()
 const models=await get('models'), origin=models.find(p=>p.upstream_model===permitted&&p.is_worker_default)
 assert.ok(origin)
 await page.getByRole('button',{name:'Settings',exact:true}).click()
 const dialog=page.getByRole('dialog')
 await dialog.getByRole('combobox',{name:'Profile',exact:true}).selectOption('')
 await dialog.getByLabel('Profile ID').fill(id)
 await dialog.getByLabel('Name',{exact:true}).fill(name)
 await dialog.getByLabel('API type').selectOption(origin.api_type)
 await dialog.getByLabel('Base URL').fill(origin.base_url)
 await dialog.getByLabel('Upstream model').fill(permitted)
 await dialog.getByLabel('Context window').fill(String(origin.context_window))
 await dialog.getByLabel('Max output').fill(String(origin.max_output))
 await dialog.getByLabel('API key').fill((await readFile(process.env.SBOX_QUALIFY_KEY_FILE,'utf8')).trim())
 await dialog.getByLabel('Vision',{exact:true}).check()
 await dialog.getByRole('button',{name:'Save model'}).click()
 await expect(dialog.getByRole('status')).toHaveText('Model saved')
 await expect(dialog.getByLabel('API key')).toHaveValue('')
 await dialog.getByLabel('Name',{exact:true}).fill(name+' model')
 await dialog.getByRole('button',{name:'Save model'}).click()
 await expect.poll(async()=>(await get('models')).find(p=>p.id===id)?.name).toBe(name+' model')
 await dialog.getByRole('button',{name:'Test connection'}).click()
 await expect(dialog.getByRole('status')).toContainText('Connected',{timeout:30000})
 await shot('01-models')
 await page.keyboard.press('Escape')
 await page.getByRole('button',{name:'New task',exact:true}).first().click()
 await dialog.getByLabel('Task name').fill(name)
 await dialog.getByLabel('New task model').selectOption(id)
 await dialog.getByRole('button',{name:'Create task',exact:true}).click()
 await expect.poll(()=>new URL(page.url()).searchParams.get('task')).toMatch(/^[a-f0-9]{24}$/)
 const task=new URL(page.url()).searchParams.get('task'),root='tasks/'+task
 assert.equal((await get(root)).model_id,id)
 const composer=page.getByLabel('Message agent')
 await composer.fill('draft '+run)
 await page.getByRole('button',{name:'Master Session'}).click()
 await page.getByRole('button',{name:name,exact:false}).filter({has:page.locator('.tree-title')}).first().click()
 await expect(composer).toHaveValue('draft '+run)
 await page.getByRole('tab',{name:'Files'}).click()
 await page.getByLabel('Import into src').setInputFiles({name:filename,mimeType:'text/plain',buffer:payload})
 await expect(page.locator('.files-view')).toContainText(filename)
 await page.getByRole('tab',{name:'Session'}).click()
 await composer.fill('Use the bash tool. Run sbx board set --phase Verify --current Copy --steps '+
  '\'[{"title":"Read","status":"done"},{"title":"Copy","status":"active"},{"title":"Report","status":"pending"}]\'. '+
  'Run sbx exec worker-a -- cp /workspace/src/'+filename+' /workspace/out/result.txt. Run sbx save --kind report --name result.txt --path /workspace/out/result.txt. Run sbx report --status success --summary "Browser copy complete" --deliverables followed by its ID. End the turn.')
 await page.getByRole('button',{name:'Send message'}).click()
 await expect(page.locator('.project-line').filter({hasText:name})).toContainText('Verify',{timeout:125000})
 await page.getByRole('tab',{name:'Files'}).click()
 await expect(page.locator('.files-view')).toContainText('Browser copy complete',{timeout:150000})
 await page.getByRole('button',{name:'Preview',exact:true}).first().click()
 await expect(page.locator('.files-view pre')).toHaveText(payload.toString().trim())
 const event=page.waitForEvent('download')
 await page.getByRole('link',{name:'Download'}).first().click()
 const file=await event
 assert.deepEqual(await readFile(await file.path()),payload)
 await shot('02-deliverables')
 const out=(await get(root+'/deliverables'))[0]
 assert.equal(out.sha256,createHash('sha256').update(payload).digest('hex'))
 await expect.poll(async()=>(await get(root)).state,{timeout:120000}).toBe('IDLE')
 console.log(JSON.stringify({task,profile:id,upstream:permitted,output:out,used_tokens:(await get(root)).used_tokens}))
 page.once('dialog',d=>d.accept())
 await page.getByRole('button',{name:'Delete '+name,exact:true}).click()
 await expect.poll(async()=>(await get('tasks')).some(t=>t.id===task)).toBe(false)
 await page.getByRole('button',{name:'Settings',exact:true}).click()
 await dialog.getByRole('combobox',{name:'Profile',exact:true}).selectOption(id)
 page.once('dialog',d=>d.accept())
 await dialog.getByRole('button',{name:'Delete model'}).click()
 await expect.poll(async()=>(await get('models')).some(p=>p.id===id)).toBe(false)
 assert.deepEqual(errors,[])
 console.log('PASS Chromium UI model create/edit/test/delete, task creation, isolated drafts, upload, live board, agent save/report, preview, verified download and task cleanup')
} finally { await browser.close() }
