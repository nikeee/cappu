import java.lang.Class;
import java.lang.Object;
import java.lang.String;
import java.lang.annotation.ElementType;
import java.lang.annotation.Retention;
import java.lang.annotation.RetentionPolicy;

@Retention(RetentionPolicy.RUNTIME)
@interface Rt {

  public abstract String value();

  public abstract int n() default 0;

  public abstract long l() default 0L;

  public abstract double d() default 0.0;

  public abstract boolean b() default false;

  public abstract Class c() default Object.class;

  public abstract ElementType e() default ElementType.TYPE;

  public abstract String[] arr() default {};

  public abstract Cl nested() default @Cl(x = 0);
}
