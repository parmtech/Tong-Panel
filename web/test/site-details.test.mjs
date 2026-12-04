import assert from 'node:assert/strict';
import test from 'node:test';
import {loadSiteDetails} from '../../cmd/tongd/ui/site-details.mjs';
const record = {TenantID:'tenant-a',SiteID:'site-a',DocumentRoot:'sites/site-a/public',CreatedAt:1,Domains:[{Name:'example.test',Kind:'primary',OwnershipState:'verified'},{Name:'alias.example.test',Kind:'alias',OwnershipState:'pending'}]};
const response = (value,status=200) => new Response(JSON.stringify(value),{status,headers:{'Content-Type':'application/json'}});
const unavailable = {message:'Site details could not be loaded. Try again.'};
const domains = count => Array.from({length:count}, (_, index) => ({Name:`site-${index}.example.test`,Kind:index===0?'primary':'alias',OwnershipState:'verified'}));

test('reads bounded authorized site details and maps domain claims',async()=>{
    let call;const got=await loadSiteDetails('site-a',async(url,options)=>{call={url,options};return response(record)});
    assert.equal(call.url,'/api/v1/sites/site-a');assert.equal(call.options.credentials,'same-origin');assert.equal(call.options.cache,'no-store');
    assert.deepEqual(got,{siteID:'site-a',documentRoot:'sites/site-a/public',domains:[{name:'example.test',kind:'primary',state:'verified'},{name:'alias.example.test',kind:'alias',state:'pending'}]});
});

test('rejects invalid IDs before calling a successful fetcher',async()=>{
    let calls=0;
    await assert.rejects(loadSiteDetails('../site',async()=>{calls++;return response(record)}),{message:'Invalid site selection.'});
    assert.equal(calls,0);
});

test('rejects malformed and cross-site records',async()=>{
    for(const bad of [{...record,SiteID:'site-b'},{...record,DocumentRoot:'sites/site-b/public'},{...record,Domains:[{Name:'<script>',Kind:'primary',OwnershipState:'verified'}]},{...record,Domains:[{Name:'example.test',Kind:'alias',OwnershipState:'verified'}]}])
        await assert.rejects(loadSiteDetails('site-a',async()=>response(bad)),unavailable);
});

test('validates tenant IDs using the backend ID grammar',async()=>{
    for(const TenantID of [' ', ' tenant-a', 'tenant-a ', '-tenant', 'tenant-', 'tenant/a', 'a'.repeat(64)])
        await assert.rejects(loadSiteDetails('site-a',async()=>response({...record,TenantID})),unavailable);
    await loadSiteDetails('site-a',async()=>response({...record,TenantID:'A_1-a'}));
});

test('rejects canonical IPv4 domains while accepting numeric DNS labels',async()=>{
    for(const Name of ['127.0.0.1','0.0.0.0','255.255.255.255'])
        await assert.rejects(loadSiteDetails('site-a',async()=>response({...record,Domains:[{...record.Domains[0],Name}]})),unavailable);
    for(const Name of ['256.0.0.1','01.2.3.4','1e-7.2.3.4'])
        await loadSiteDetails('site-a',async()=>response({...record,Domains:[{...record.Domains[0],Name}]}));
});

test('rejects additional SiteRecord and DomainClaim properties',async()=>{
    for(const bad of [{...record,Unexpected:true},{...record,Domains:[{...record.Domains[0],Unexpected:true}]}])
        await assert.rejects(loadSiteDetails('site-a',async()=>response(bad)),unavailable);
});

test('rejects 34 otherwise valid unique domains and accepts 33',async()=>{
    await loadSiteDetails('site-a',async()=>response({...record,Domains:domains(33)}));
    await assert.rejects(loadSiteDetails('site-a',async()=>response({...record,Domains:domains(34)})),unavailable);
});

test('rejects oversized otherwise valid JSON while accepting the exact byte limit',async()=>{
    const json=JSON.stringify(record);
    const padded=size=>new Response(json+' '.repeat(size-json.length),{headers:{'Content-Type':'application/json'}});
    await loadSiteDetails('site-a',async()=>padded(16384));
    await assert.rejects(loadSiteDetails('site-a',async()=>padded(16385)),unavailable);
});

test('rejects malformed or oversized declared lengths before reading and cancels the body',async()=>{
    for(const length of ['invalid','16385']) {
        let pulls=0,cancelled=false;
        const reply=new Response(new ReadableStream({pull(){pulls++;},cancel(){cancelled=true;}},{highWaterMark:0}),{
            headers:{'Content-Type':'application/json','Content-Length':length},
        });
        await assert.rejects(loadSiteDetails('site-a',async()=>reply),unavailable);
        assert.equal(pulls,0);assert.equal(cancelled,true);
    }
});

test('compares unencoded and identity lengths but permits decoded encoded bodies',async()=>{
    const json=JSON.stringify(record);
    for(const encoding of [null,'identity','Identity,  IDENTITY']) {
        for(const length of [json.length-1,json.length+1]) {
            await assert.rejects(loadSiteDetails('site-a',async()=>new Response(json,{headers:{
                'Content-Type':'application/json','Content-Length':String(length),...(encoding?{'Content-Encoding':encoding}:{}),
            }})),unavailable);
        }
        await loadSiteDetails('site-a',async()=>new Response(json,{headers:{
            'Content-Type':'application/json','Content-Length':String(json.length),...(encoding?{'Content-Encoding':encoding}:{}),
        }}));
    }
    await loadSiteDetails('site-a',async()=>new Response(json,{headers:{'Content-Type':'application/json'}}));
    for(const encoding of ['gzip','identity, gzip']) {
        await loadSiteDetails('site-a',async()=>new Response(json,{headers:{
            'Content-Type':'application/json','Content-Length':'10','Content-Encoding':encoding,
        }}));
    }
});

test('copies reused views from oversized source backing buffers as they arrive',async()=>{
    const json=new TextEncoder().encode(JSON.stringify(record));
    const backing=new Uint8Array(32768);
    const view=backing.subarray(7,8);
    let offset=0;
    const reply=new Response(new ReadableStream({pull(controller){
        if(offset===json.length) {controller.close();return;}
        view[0]=json[offset++];controller.enqueue(view);
    }},{highWaterMark:0}),{headers:{'Content-Type':'application/json'}});
    const got=await loadSiteDetails('site-a',async()=>reply);
    assert.equal(got.domains[0].name,'example.test');
    assert.equal(offset,json.length);
});

test('maps authorization and missing-site responses to fixed guidance',async()=>{
    for(const [status,message] of [[401,'A secure browser session is required to view sites.'],[403,'Your account cannot view sites.'],[404,'This site is not available in your workspace.']])
        await assert.rejects(loadSiteDetails('site-a',async()=>response({private:'internal'},status)),{message});
});

test('cancellation rejects even if transport ignores abort',async()=>{
    const controller=new AbortController();const pending=loadSiteDetails('site-a',()=>new Promise(()=>{}),controller.signal);controller.abort();await assert.rejects(pending,unavailable);
});
