/* Dump the structural projection of the canvas node schema
   (frontend-src/src/nodeSchema.js) to
   frontend-src/src/nodeSchema.snapshot.json.

   The snapshot is the contract lock between the frontend form
   schema and the backend declarative schema
   (internal/workflow/workflow/schema.go): the frontend test
   asserts nodeSchema.js still projects to the snapshot, and the
   Go contract test asserts the backend schema equals it. Change
   a field on either side -> regenerate here and update the other
   side, or a test fails. Presentation (label/help/placeholder/
   when) is frontend-only and deliberately not projected.

   Usage: node scripts/dump-node-schema.mjs */
import {writeFileSync} from 'node:fs'
import {dirname,join} from 'node:path'
import {fileURLToPath} from 'node:url'
import {NODE_FIELDS,DEFAULT_PRESET,ROLES} from '../frontend-src/src/nodeSchema.js'
import {NODE_TYPES} from '../frontend-src/src/lib.js'

export function projectNodeSchema(){
 const types={}
 for(const type of Object.keys(NODE_TYPES)){
  if(type==='custom')continue /* dynamic: definition-declared */
  types[type]={
   default_preset:DEFAULT_PRESET[type]??'',
   fields:(NODE_FIELDS[type]||[]).map(f=>({
    key:f.k,
    kind:f.kind,
    store:f.store||'',
    required:!!f.req,
    options:(f.options||[]).map(o=>Array.isArray(o)?o[0]:o),
    min:f.min??null,
    max:f.max??null,
   })),
  }
 }
 return {roles:ROLES,types}
}

if(process.argv[1]===fileURLToPath(import.meta.url)){
 const root=join(dirname(fileURLToPath(import.meta.url)),'..')
 const out=join(root,'frontend-src/src/nodeSchema.snapshot.json')
 writeFileSync(out,JSON.stringify(projectNodeSchema(),null,1)+'\n')
 console.log('wrote',out)
}
