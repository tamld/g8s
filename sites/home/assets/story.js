// The g8s story: one continuous scene, played as a film.
// Everything is a function of p (0..6), the position in the story.
// Colours carry the meaning: pale blue is your code, orange is what the agent touched, yellow is what only
// a person controls, deep blue is g8s. A light background means a gate is there, a dark one means nothing
// stops the agent.
import * as T from './vendor/three.module.js';
const cl=x=>Math.min(1,Math.max(0,x)), ss=x=>{x=cl(x);return x*x*(3-2*x)}, seg=(p,a,b)=>ss((p-a)/(b-a)), mix=(a,b,t)=>a+(b-a)*t;
const V=(x,y,z)=>new T.Vector3(x,y,z), C=h=>new T.Color(h);
const INK=C('#474E78'),BLUE=C('#8FA5F2'),SKY=C('#B9C7F8'),ORANGE=C('#FF8259'),YELLOW=C('#F6CB62'),WHITE=C('#FFFFFF'),G8S='#4259C9';
const cv=document.getElementById('c');
const calm=matchMedia('(prefers-reduced-motion: reduce)');
// No WebGL: this throws, the page keeps its plain list of scenes.
const R=new T.WebGLRenderer({canvas:cv,antialias:true});
R.setPixelRatio(Math.min(devicePixelRatio,1.75));R.shadowMap.enabled=true;R.shadowMap.type=T.PCFSoftShadowMap;
const S=new T.Scene(),cam=new T.PerspectiveCamera(36,1,.1,200);
S.background=C('#EEF0F8');
S.add(new T.HemisphereLight(0xffffff,0xc9cbd6,2.3));
const sun=new T.DirectionalLight(0xffffff,1.5);sun.position.set(-9,20,12);sun.target.position.set(1,0,0);sun.castShadow=true;
sun.shadow.mapSize.set(2048,2048);Object.assign(sun.shadow.camera,{left:-19,right:19,top:15,bottom:-15,near:1,far:60});sun.shadow.bias=-.0006;sun.shadow.normalBias=.03;
S.add(sun,sun.target);
const mat=(c,o={})=>new T.MeshLambertMaterial({color:c,...o});
// Every block has round corners: a rounded outline, raised along y with a bevel.
const round=(w,h,d,r=Math.min(w,h,d)*.24)=>{const e=Math.min(r,h/2)*.6,x=w/2-e,z=d/2-e,k=Math.max(.001,r-e),s=new T.Shape();
 s.moveTo(k-x,-z);s.lineTo(x-k,-z);s.quadraticCurveTo(x,-z,x,k-z);s.lineTo(x,z-k);s.quadraticCurveTo(x,z,x-k,z);s.lineTo(k-x,z);s.quadraticCurveTo(-x,z,-x,z-k);s.lineTo(-x,k-z);s.quadraticCurveTo(-x,-z,k-x,-z);
 const g=new T.ExtrudeGeometry(s,{depth:h-2*e,bevelSize:e,bevelThickness:e,bevelSegments:4,curveSegments:6});g.rotateX(-Math.PI/2);g.translate(0,e-h/2,0);return g};
const box=(w,h,d,m,r)=>{const b=new T.Mesh(round(w,h,d,r),m);b.castShadow=b.receiveShadow=true;return b};

// City: 7 x 7 files, the middle one is the trusted core.
const N=7,G=1.25,MID=24,ASK=38,RX=-6,CX=9;
const H=[...Array(49)].map((_,i)=>.55+((i*37)%11)/11*1.7);H[MID]=3.1;H[ASK]=1.5;
const at=i=>V((i%N-3)*G,0,(Math.floor(i/N)-3)*G);
const touched=[ASK,39,32,31,30,37,44,45,46,33,26,19,12,5];   // the walk with no gate
const strays=[39,31];                                       // what it also touches in the copy
const city=x=>{const g=new T.Group();g.position.x=x;const plate=box(9.6,.5,9.6,mat('#FFFFFF'),.5);plate.position.y=-.25;
 const m=new T.InstancedMesh(round(.96,1,.96,.22),mat('#FFFFFF'),49);m.castShadow=m.receiveShadow=true;m.frustumCulled=false;
 for(let i=0;i<49;i++)m.setColorAt(i,BLUE);g.add(plate,m);S.add(g);return{g,m}};
const repo=city(RX),copy=city(CX);
const ring=new T.Mesh(new T.TorusGeometry(.95,.09,10,40),mat('#FFFFFF'));ring.rotation.x=Math.PI/2;repo.g.add(ring);

// Outside the project: where nobody sent the agent.
const out=new T.Group();out.position.set(RX+3.75,0,-10);const op=box(3.2,.5,3.2,mat('#FFFFFF'),.5);op.position.y=-.25;
const omat=mat(BLUE),ob=box(1.3,1.5,1.3,omat);ob.position.y=.75;out.add(op,ob);S.add(out);
const trail=box(.34,.12,1,mat(ORANGE));S.add(trail);

// The agent: a small round robot.
const agent=new T.Group(),am=mat(ORANGE),dk=mat(INK);
const body=new T.Mesh(new T.CapsuleGeometry(.62,.42,8,24),am),visor=new T.Mesh(new T.CapsuleGeometry(.24,.5,6,16),dk);
visor.rotation.z=Math.PI/2;visor.position.set(0,.3,.5);
const eye=x=>{const e=new T.Mesh(new T.SphereGeometry(.09,12,12),new T.MeshBasicMaterial({color:'#fff'}));e.position.set(x,.3,.74);return e};
const mast=new T.Mesh(new T.CylinderGeometry(.04,.04,.4),dk);mast.position.y=1;const tip=new T.Mesh(new T.SphereGeometry(.12,12,12),mat('#fff'));tip.position.y=1.24;
const hand=x=>{const h=new T.Mesh(new T.SphereGeometry(.2,14,14),am);h.position.set(x,-.15,.25);return h};
agent.add(body,visor,eye(-.2),eye(.2),mast,tip,hand(-.78),hand(.78));agent.traverse(o=>{if(o.isMesh)o.castShadow=true});S.add(agent);

// Receipt.
const tc=document.createElement('canvas');tc.width=512;tc.height=640;const tex=new T.CanvasTexture(tc);tex.colorSpace=T.SRGBColorSpace;
function drawTicket(){const x=tc.getContext('2d');x.fillStyle='#fff';x.fillRect(0,0,512,640);x.fillStyle='#2A3054';x.font='600 74px Figtree,Arial';x.fillText('Receipt',38,108);x.fillRect(38,140,436,8);
 x.font='34px ui-monospace,Consolas,monospace';['path','internal/config','/*.go','','uses   1','signed'].forEach((s,i)=>x.fillText(s,38,208+i*52));x.fillStyle='#F6CB62';x.fillRect(0,548,512,92);tex.needsUpdate=true}
drawTicket();document.fonts?.ready.then(drawTicket);
const ticket=new T.Mesh(new T.BoxGeometry(1.7,2.12,.06),[0,0,0,0,1,0].map(f=>f?new T.MeshBasicMaterial({map:tex}):mat('#fff')));ticket.castShadow=true;S.add(ticket);

// Bridge and gate.
const bridge=box(6.4,.3,2.6,mat('#FFFFFF'));bridge.position.set(1.5,-.15,ASKZ());S.add(bridge);
function ASKZ(){return at(ASK).z}
const gate=new T.Group();gate.position.set(1.2,0,ASKZ());
const post=z=>{const b=box(.6,4.2,.6,dk);b.position.set(0,2.1,z);return b},beam=box(.8,.8,4.4,dk);beam.position.y=4.2;
const lamp=new T.Mesh(new T.SphereGeometry(.3,18,18),new T.MeshBasicMaterial({color:'#fff'}));lamp.position.set(.5,4.2,0);
const arm=new T.Group();arm.position.set(0,1.1,-1.6);for(let i=0;i<7;i++){const b=box(.22,.32,.44,mat(i%2?'#fff':INK));b.position.z=.3+i*.44;arm.add(b)}
const sc=document.createElement('canvas');sc.width=512;sc.height=128;const stx=new T.CanvasTexture(sc);stx.colorSpace=T.SRGBColorSpace;
const drawSign=()=>{const x=sc.getContext('2d');x.fillStyle=G8S;x.fillRect(0,0,512,128);x.fillStyle='#fff';x.font='600 108px Figtree,Arial';x.textAlign='center';x.fillText('g8s',256,102);stx.needsUpdate=true};drawSign();document.fonts?.ready.then(drawSign);
const sign=new T.Mesh(new T.PlaneGeometry(3.3,.82),new T.MeshBasicMaterial({map:stx}));sign.position.set(.415,4.95,0);sign.rotation.y=Math.PI/2;const sb=box(.8,1.06,3.84,mat(G8S));sb.position.y=4.95;gate.add(sign,sb);
gate.add(post(-1.9),post(1.9),beam,lamp,arm);S.add(gate);
const pk=[ASK,...strays].map(()=>{const b=box(.92,.92,.92,mat(ORANGE));S.add(b);return b});

// The core and the human key.
const bars=new T.Group();for(let i=0;i<12;i++){const s=Math.floor(i/4),b=box(.07,3.7,.07,dk),e=-.66+(i%4)*.44;const p=[[e,-.66],[e,.66],[-.66,e]][s];b.position.set(p[0],1.85,p[1]);bars.add(b)}
const cap=box(1.5,.12,1.5,dk);cap.position.y=3.7;bars.add(cap);repo.g.add(bars);
const key=new T.Group(),km=mat(YELLOW);const bow=new T.Mesh(new T.TorusGeometry(.42,.14,12,28),km);bow.position.y=1.5;const st=box(.2,1.6,.2,km);st.position.y=.4;const t1=box(.5,.18,.2,km);t1.position.set(.28,-.2,0);const t2=box(.36,.18,.2,km);t2.position.set(.22,.12,0);
key.add(bow,st,t1,t2);key.traverse(o=>{if(o.isMesh)o.castShadow=true});S.add(key);

// Labels that follow things.
const tags=document.getElementById('tags');
const tag=(s,o,y,on)=>{const e=document.createElement('span');e.textContent=s;tags.append(e);return{e,o,y,on}};
const anchor=(x,y,z)=>{const o=new T.Object3D();o.position.set(x,y,z);S.add(o);return o};
const L=[tag('the file you asked for',anchor(RX+at(ASK).x,H[ASK]+.7,at(ASK).z),0,p=>p<.5),tag('outside your project',out,2.5,p=>p>.7&&p<1.4),
 tag('your repository',anchor(RX-2,3.4,-3.6),0,p=>p>2.65&&p<3.4),tag('its own copy',anchor(CX+1,3.4,-3.6),0,p=>p>2.75&&p<3.4),tag('not on the receipt',pk[2],1.2,p=>p>3.8&&p<4.12),tag('your key',key,2.3,p=>p>4.75&&p<5.2),tag('the one file that changed',anchor(RX+at(ASK).x,H[ASK]+.75,at(ASK).z),0,p=>p>5.85)];

const SHOT=[[V(5,9,15),V(-5.4,1.2,0)],[V(-3,16,15),V(-5.4,0,-2.6)],[V(1.4,5,12.4),V(-.6,3.1,3.4)],[V(17,13,17),V(3.4,0,-.5)],[V(7.4,5.6,12.5),V(1.2,1.5,1.4)],[V(-11,9,14),V(-6,3,0)],[V(4,10,16),V(-5.4,.8,0)]];
const BG=['#EEF0F8','#2A3054','#EEF0F8','#EEF0F8','#EEF0F8','#EEF0F8','#EEF0F8'].map(C);
const home=V(-.6,2.9,3.6),q=new T.Object3D(),col=C('#fff'),v=V(0,0,0),look=V(0,0,0);
const shade=i=>i===MID?YELLOW:i%3?BLUE:SKY;

function pose(p,t){
 const c=seg(p,.3,1)*touched.length,back=seg(p,1.3,1.75),made=seg(p,2.25,2.85),gone=seg(p,5.25,5.8),land=seg(p,5.2,5.85),done=seg(p,5.8,6);
 for(let i=0;i<49;i++){const a=at(i),k=touched.indexOf(i),hit=k<0?0:cl(c-k)*(1-back),bad=k>0?hit:0;
  q.position.set(a.x+bad*Math.sin(i)*.25,H[i]/2+bad*.35,a.z);q.rotation.set(bad*Math.sin(i*3)*.28,bad*.5*Math.cos(i),bad*Math.cos(i*5)*.28);q.scale.set(1,H[i],1);
  let h=hit;if(i===ASK)h=Math.max(hit,seg(p,5.75,5.85));
  q.updateMatrix();repo.m.setMatrixAt(i,q.matrix);col.copy(shade(i)).lerp(ORANGE,h);if(i===ASK)col.lerp(WHITE,done);repo.m.setColorAt(i,col);
  const s=[ASK,...strays].indexOf(i),w=s<0?0:seg(p,2.8+s*.07,2.95+s*.07),taken=s<0?0:seg(p,3.4,3.5);
  q.position.set(a.x,H[i]/2*(1-taken*.35),a.z);q.rotation.set(0,0,0);q.scale.set(1,H[i]*(1-taken*.35),1);q.updateMatrix();copy.m.setMatrixAt(i,q.matrix);copy.m.setColorAt(i,col.copy(shade(i)).lerp(ORANGE,w))}
 for(const x of[repo.m,copy.m]){x.instanceMatrix.needsUpdate=true;x.instanceColor.needsUpdate=true}
 copy.g.visible=made>.01&&gone<.99;copy.g.position.set(mix(RX,CX,made),Math.sin(made*Math.PI)*4-gone*9,0);copy.g.scale.setScalar(mix(.6,1,made)*(1-gone*.5));
 ring.position.set(at(ASK).x,H[ASK]+.12+Math.sin(t*2)*.05,at(ASK).z);ring.visible=p<.75||p>1.6;
 const reach=seg(p,.85,1.02)*(1-back);trail.visible=reach>.01;const z0=-4.7,z1=-8.5;trail.scale.z=Math.max(.01,(z0-z1)*reach);trail.position.set(RX+3.75,.02,z0-(z0-z1)*reach/2);omat.color.copy(BLUE).lerp(ORANGE,seg(p,.98,1.06)*(1-back));
 // agent
 const f=Math.min(touched.length-1.001,Math.max(0,c-.5)),k=Math.floor(f),a=at(touched[k]),b=at(touched[k+1]),e=ss(f-k);
 v.set(RX+mix(a.x,b.x,e),mix(H[touched[k]],H[touched[k+1]],e)+1.35+Math.sin((f-k)*Math.PI)*.8,mix(a.z,b.z,e));
 const go=seg(p,.15,.35)*(1-back);agent.position.copy(home).lerp(v,go);
 const away=seg(p,.95,1.04)*(1-back);agent.position.lerp(v.set(out.position.x,3,out.position.z),away);
 const inn=seg(p,2.35,2.85);agent.position.lerp(v.set(CX+at(ASK).x+Math.sin(seg(p,2.85,3.1)*Math.PI*2)*.7,H[ASK]+1.6,at(ASK).z),inn);
 agent.position.y+=Math.sin(inn*Math.PI)*3+(calm.matches?0:Math.sin(t*2.2)*.09);
 agent.position.lerp(v.set(-.2,3,4.2),seg(p,5.2,5.75));
 agent.rotation.y=mix(.45,go>.3?-.3:.45,go)+Math.sin(t*.9)*.12;agent.rotation.z=go*Math.sin(c*3)*.18;
 // receipt
 const tk=seg(p,1.45,1.95),use=seg(p,4,4.3);ticket.visible=tk>.01&&use<.99;v.copy(agent.position).add(look.set(1.75,.25,.5));ticket.position.set(v.x,mix(13,v.y,tk),v.z);ticket.rotation.set(0,mix(3.4,.22,tk)+Math.sin(t)*.05,0);ticket.scale.setScalar(1-use);
 // bridge, gate, parcels
 const g=seg(p,3.05,3.45),gg=g*(1-gone);bridge.visible=gate.visible=gg>.01;bridge.scale.x=Math.max(.01,gg);gate.scale.setScalar(Math.max(.01,gg));
 // The gate refuses the whole attempt; a second one, with one file, passes.
 const run=seg(p,3.45,3.75),bump=seg(p,3.75,3.95),drop=seg(p,4.1,4.25),pass=seg(p,4.28,4.5),lz=ASKZ();
 arm.rotation.x=-seg(p,4.2,4.3)*(1-seg(p,4.5,4.58))*1.25;lamp.material.color.copy(WHITE).lerp(ORANGE,seg(p,3.72,3.78)*(1-drop));
 pk.forEach((b,i)=>{b.visible=p>3.42&&(i?gone<.9:p<5.86);const s=at([ASK,...strays][i]);const x0=CX+s.x,y0=H[[ASK,...strays][i]]+.6;
  if(!i){b.position.set(mix(x0,2.9,run),mix(y0,.5,run)+Math.sin(run*Math.PI)*1.4,mix(s.z,lz,run));b.position.x=mix(b.position.x+bump*.9,-.8,pass);b.position.y+=Math.sin(bump*Math.PI)*.8;
   b.position.lerp(v.set(RX+at(ASK).x,H[ASK]+.5,lz),land);b.position.y+=Math.sin(land*Math.PI)*3;b.scale.setScalar(1);b.rotation.set(0,land*Math.PI,0)}
  else{const d=i-1;b.position.set(mix(x0,2.4+d*.2,run),mix(y0,.5,run)+Math.sin(run*Math.PI)*(1.9+d*.6),mix(s.z,lz+(d?-.75:.75),run));
   b.position.x+=bump*(1.1+d*.7);b.position.y+=Math.sin(bump*Math.PI)*1.1;b.position.z+=bump*(d?-.1:.15);b.rotation.set(0,bump*(.5+d),0);b.scale.setScalar(Math.max(.001,1-drop))}});
 // key
 const kd=seg(p,4.45,4.75),kt=seg(p,4.72,4.92),ko=seg(p,5.2,5.5);key.visible=kd>.01&&ko<.99;key.position.set(RX,mix(13,4.35,kd)+ko*9,0);key.rotation.y=kt*Math.PI/2+.5;
 bars.scale.y=1;bars.position.y=-kt*(1-ko)*3.1;
 // camera and colour
 const i=Math.min(5,Math.floor(p)),m=i===4?seg(p,4.42,5):ss(p-i);cam.position.copy(SHOT[i][0]).lerp(SHOT[i+1][0],m);look.copy(SHOT[i][1]).lerp(SHOT[i+1][1],m);
 const wide=stage.clientWidth>760,fit=Math.max(1,(wide?1.55:.92)/cam.aspect);cam.position.sub(look).multiplyScalar(fit).add(look);cam.lookAt(look);
 S.background.copy(BG[i]).lerp(BG[i+1],m);
}
const stage=document.getElementById('top'),H0=()=>stage.clientHeight;
function size(){const w=stage.clientWidth,h=H0();R.setSize(w,h,false);cam.aspect=w/h;w>760?cam.setViewOffset(w,h,-w*.17,0,w,h):cam.setViewOffset(w,h,0,h*.17,w,h);cam.updateProjectionMatrix()}
// The film: hold on scene i, then travel to scene i+1. Seconds.
const HOLD=[3.4,2.8,3.4,2.8,3,3.4],MOVE=[3.6,2.6,3,3,4.6,3.2],AT=[0];HOLD.forEach((h,i)=>AT.push(AT[i]+h+MOVE[i]));const END=AT[6];
const where=s=>{const i=Math.min(5,AT.findLastIndex(a=>a<=s));return s>=END?6:i+cl((s-AT[i]-HOLD[i])/MOVE[i])};
const cards=[...document.querySelectorAll('.s')],play=document.getElementById('play'),ch=document.getElementById('ch');
ch.innerHTML=['One file','No gate','Receipt','A copy','The gate','Your key','Result'].map(n=>`<button type="button" aria-label="${n}">${n}<i></i></button>`).join('');
const chs=[...ch.children];let sec=0,going=!calm.matches,shown=-1,last=0;
const jump=i=>{sec=AT[i];ui()},ui=()=>{play.textContent=going?'Pause':sec>=END?'Replay':'Play'};
chs.forEach((b,i)=>b.onclick=()=>jump(i));play.onclick=()=>{if(!going&&sec>=END)sec=0;going=!going;ui()};
document.getElementById('bar').addEventListener('keydown',e=>{const d={ArrowRight:1,ArrowLeft:-1}[e.key];if(d){e.preventDefault();jump(Math.min(6,Math.max(0,shown+d)))}});
let cur=0;ui();
function labels(p){for(const l of L){l.o.getWorldPosition(v);v.y+=l.y;v.project(cam);const s=l.on(p)&&v.z<1;l.e.style.opacity=s?1:0;if(s){const w=l.e.offsetWidth;l.e.style.transform=`translate(${Math.min(stage.clientWidth-w-8,Math.max(8,(v.x+1)/2*stage.clientWidth-w/2))}px,${(1-v.y)/2*H0()-28}px)`}}}
function frame(ms){requestAnimationFrame(frame);const dt=Math.min(.1,(ms-last)/1000);last=ms;if(document.hidden||scrollY>H0()*.9)return;
 if(going){sec=Math.min(END,sec+dt);if(sec>=END){going=false;ui()}}
 const to=where(sec);cur=calm.matches?Math.round(to):Math.abs(cur-to)>.6?to:mix(cur,to,.25);if(Math.abs(cur-to)<.0005)cur=to;
 const n=Math.round(cur);if(n!==shown){shown=n;cards.forEach((c,i)=>c.classList.toggle('on',i===n));chs.forEach((b,i)=>b.setAttribute('aria-current',i===n))}
 chs.forEach((b,i)=>b.lastChild.style.clipPath=`inset(0 ${100-100*(i<6?cl((sec-AT[i])/(AT[i+1]-AT[i])):sec>=END?1:0)}% 0 0 round 99px)`);
 // The page follows the film: light text on the dark scene, and the verdict in the gate scene.
 stage.classList.toggle('night',cur>.5&&cur<1.5);stage.dataset.gate=cur<4.27?'no':'yes';
 pose(cur,calm.matches?0:ms/1000);R.render(S,cam);labels(cur)}
stage.classList.add('live');addEventListener('resize',size);size();requestAnimationFrame(frame);
